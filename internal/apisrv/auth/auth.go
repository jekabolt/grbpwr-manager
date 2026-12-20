package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"log/slog"

	"github.com/go-chi/jwtauth/v5"
	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/auth/pwhash"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/ratelimit"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/ttlsweep"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// AuthMetadataKey is header key to match auth token
	AuthMetadataKey = "Grpc-Metadata-Authorization"
)

// Brute-force throttling for the admin auth RPCs. These endpoints gate admin
// account creation/deletion, password changes and login, and are exposed to the
// internet, so unlimited online password guessing against an admin account or
// the master password must be stopped. PBKDF2 slows each guess but does not cap
// the total, so we add an in-memory sliding-window limiter (the same primitive
// the frontend service uses) keyed by client IP and, where present, by the
// targeted username. Limits are intentionally tight for admin auth.
const (
	// authRateWindow is the sliding window over which auth attempts are counted.
	authRateWindow = time.Minute
	// authMaxPerIP caps auth attempts per client IP per window (network-wide
	// guessing, e.g. against the master password which has no username key).
	authMaxPerIP = 10
	// authMaxPerUser caps auth attempts per targeted username per window
	// (tighter, since a single account should never see this many attempts).
	authMaxPerUser = 5
	// teamLogoMaxPerIP is generous enough for several large team lists and browser retries while
	// bounding cache-busting metadata/BLOB reads on the public logo route.
	teamLogoMaxPerIP = 300
)

// Server implements the heartbeat service.
type Server struct {
	auth.UnimplementedAuthServiceServer
	// platform is the control plane in teams mode (platform.go); zero = teams mode off.
	platform platformHandle
	// creds is the control plane's password write in teams mode (SetPlatform); nil = mode OFF.
	creds credentialPlane
	// edge is the tenant binder (edge.go); nil = single-tenant chain.
	edge Edge

	adminRepository dependency.Admin
	pwhash          *pwhash.PasswordHasher
	JwtAuth         *jwtauth.JWTAuth
	jwtTTL          time.Duration
	jwtExpectations *jwt.Expectations
	c               *Config
	masterHash      string
	rateLimiter     *authRateLimiter

	// adminIDs caches username → admins.id for the AI ledger's actor (see adminIDFor): string →
	// adminIDEntry. adminIDFlight coalesces concurrent misses of one username into one lookup.
	// adminIDTTL is its window, now its clock (a field so a test can move it).
	adminIDs      sync.Map
	adminIDFlight singleflight.Group
	adminIDTTL    time.Duration
	now           func() time.Time

	// adminStates is the short-lived account existence/disabled cache used by both admin
	// authentication paths. adminStateGeneration prevents a lookup that raced an explicit
	// invalidation from putting the old state back into the cache.
	adminStateMu         sync.Mutex
	adminStates          map[string]adminAccountStateEntry
	adminStateGeneration map[string]uint64
	adminStateFlight     singleflight.Group
	adminStateTTL        time.Duration
	adminStateStaleTTL   time.Duration
	// adminSweep (under adminStateMu) drops adminStates past their stale window and adminIDs past
	// their TTL at most once a minute: a (team, username) nobody signs in with again is forgotten.
	adminSweep ttlsweep.Clock
}

// adminCacheMax caps adminStates; above it the map is dropped (misses, never a wrong answer).
const adminCacheMax = 50000

// adminIDCacheTTL is how long one username → admin id answer — or one failed lookup — is reused.
// The id only labels AI ledger rows beside the username (which stays the primary actor key), so a
// five-minute-old answer costs nothing, while a lookup on every admin RPC would put a DB round trip
// in front of every handler.
const adminIDCacheTTL = 5 * time.Minute

// adminIDLookupTimeout bounds the one lookup per window, so a slow DB delays an admin RPC by at most
// this much before the call goes on with the username alone.
const adminIDLookupTimeout = 2 * time.Second

const (
	// A disabled or deleted account is rejected no later than this window when another
	// process made the change. Mutations in this process invalidate the cache immediately.
	adminAccountStateTTL = 15 * time.Second
	// A recently verified state may be reused briefly when MySQL is unavailable. This avoids
	// logging every signed-in admin out on a transient blip without turning the cache into an
	// unbounded fail-open path.
	adminAccountStateStaleTTL = 2 * time.Minute
	// After one failed refresh, avoid hammering an unhealthy database on every request.
	adminAccountStateRetryTTL = 5 * time.Second
	adminAccountLookupTimeout = 2 * time.Second
)

type adminIDEntry struct {
	id      *int // nil = unknown (no such admin, or the lookup failed)
	expires time.Time
}

type adminAccountStateEntry struct {
	exists     bool
	disabled   bool
	expires    time.Time
	staleUntil time.Time
}

// authRateLimiter throttles brute-force attempts against the admin auth RPCs.
// It reuses the same in-memory sliding-window limiter primitive the frontend
// service uses (ratelimit.MultiKeyLimiter is built from these), keyed per IP
// and per targeted username.
type authRateLimiter struct {
	ip     *ratelimit.Limiter
	user   *ratelimit.Limiter
	logoIP *ratelimit.Limiter
	// cardIP is GetTeamCard's per-IP limit: the logo route's size, its own bucket.
	cardIP *ratelimit.Limiter
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{
		ip:     ratelimit.NewLimiter(authRateWindow, authMaxPerIP),
		user:   ratelimit.NewLimiter(authRateWindow, authMaxPerUser),
		logoIP: ratelimit.NewLimiter(authRateWindow, teamLogoMaxPerIP),
		cardIP: ratelimit.NewLimiter(authRateWindow, teamLogoMaxPerIP),
	}
}

// stop terminates the cleanup goroutines of both underlying limiters.
func (l *authRateLimiter) stop() {
	l.ip.Stop()
	l.user.Stop()
	l.logoIP.Stop()
	l.cardIP.Stop()
}

// check applies the per-IP limit always and, when a username is supplied, the
// tighter per-username limit. It returns a ResourceExhausted gRPC error so the
// throttled response is distinct from a normal failed login at the transport
// level. An empty ip is still rate limited as a single bucket (fail closed
// rather than skip when the client-IP middleware did not populate it).
func (l *authRateLimiter) check(ip, username string) error {
	if !l.ip.Allow(ip) {
		return status.Errorf(codes.ResourceExhausted, "too many attempts, please try again later")
	}
	if username != "" && !l.user.Allow(username) {
		return status.Errorf(codes.ResourceExhausted, "too many attempts, please try again later")
	}
	return nil
}

// Config contains the configuration for the auth server.
type Config struct {
	JWTSecret                string `mapstructure:"jwt_secret"`
	JWTIssuer                string `mapstructure:"jwt_issuer"`
	JWTAudience              string `mapstructure:"jwt_audience"`
	MasterPassword           string `mapstructure:"master_password"`
	PasswordHasherSaltSize   int    `mapstructure:"password_hasher_salt_size"`
	PasswordHasherIterations int    `mapstructure:"password_hasher_iterations"`
	JWTTTL                   string `mapstructure:"jwt_ttl"`
}

// New creates a new auth server.
func New(c *Config, ar dependency.Admin) (*Server, error) {

	// An empty HS256 secret would validate any token signed with an empty key,
	// allowing trivial admin token forgery. Fail closed at startup — and also
	// reject a too-short secret, since HS256 strength equals the key's strength.
	if c.JWTSecret == "" {
		return nil, fmt.Errorf("auth.jwt_secret is required")
	}
	if err := jwt.RequireStrongSecret("auth.jwt_secret", c.JWTSecret); err != nil {
		return nil, err
	}

	// Trim surrounding whitespace: secret managers / env injection frequently add
	// a trailing newline, which would otherwise make the master password never
	// match what callers send. Fail closed only if it's unset (a functional
	// requirement); merely warn if it's weak, so a legacy short password logs loudly
	// but does not block startup. This is a human-entered password, so the floor is
	// softer than for machine secrets.
	masterPassword := strings.TrimSpace(c.MasterPassword)
	if masterPassword == "" {
		return nil, fmt.Errorf("auth.master_password is required")
	}
	if len(masterPassword) < 12 {
		slog.Warn("weak auth.master_password — rotate to at least 12 characters",
			"got_chars", len(masterPassword))
	}

	ph, err := pwhash.New(c.PasswordHasherSaltSize, c.PasswordHasherIterations)
	if err != nil {
		return nil, fmt.Errorf("failed to create password hasher: %w", err)
	}
	hash, err := ph.HashPassword(masterPassword)
	if err != nil {
		return nil, fmt.Errorf("failed to hash master password: %w", err)
	}

	if err := ph.Validate(masterPassword, hash); err != nil {
		return nil, fmt.Errorf("failed to validate master password: %w", err)
	}

	ttl, err := time.ParseDuration(c.JWTTTL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse jwt ttl: %w", err)
	}
	var jwtExp *jwt.Expectations
	if c.JWTIssuer != "" || c.JWTAudience != "" {
		jwtExp = &jwt.Expectations{Issuer: c.JWTIssuer, Audience: c.JWTAudience}
	}
	s := &Server{
		adminRepository:      ar,
		pwhash:               ph,
		JwtAuth:              jwtauth.New("HS256", []byte(c.JWTSecret), nil),
		jwtTTL:               ttl,
		jwtExpectations:      jwtExp,
		c:                    c,
		masterHash:           hash,
		rateLimiter:          newAuthRateLimiter(),
		adminIDTTL:           adminIDCacheTTL,
		now:                  time.Now,
		adminStates:          make(map[string]adminAccountStateEntry),
		adminStateGeneration: make(map[string]uint64),
		adminStateTTL:        adminAccountStateTTL,
		adminStateStaleTTL:   adminAccountStateStaleTTL,
	}

	return s, nil
}

// StopRateLimiter terminates the auth rate-limiter cleanup goroutines. Called
// from App.Stop so the limiters follow the same lifecycle discipline as the
// other background components (idempotent).
func (s *Server) StopRateLimiter() {
	if s.rateLimiter != nil {
		s.rateLimiter.stop()
	}
	s.closePlatformService()
}

func (s *Server) jwtIssueOpts() *jwt.IssueOpts {
	if s.c.JWTIssuer == "" && s.c.JWTAudience == "" {
		return nil
	}
	return &jwt.IssueOpts{Issuer: s.c.JWTIssuer, Audience: s.c.JWTAudience}
}

// Login get auth token for provided username and password.
func (s *Server) Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResponse, error) {
	username := strings.ToLower(req.Username)
	ip := middleware.GetClientIP(ctx)
	attemptKey := platformauth.AuthAttemptKey("legacy-password", username, ip)
	policy := platformstore.AuthAttemptPolicy{Window: platformauth.PasswordFailureWindow,
		MaxFailures: platformauth.MaxPasswordFailures, BlockFor: platformauth.PasswordFailureWindow}

	// The coarse source bucket bounds rotating fabricated usernames before any database or PBKDF2
	// work. In single-tenant mode the existing username bucket remains the second in-process guard;
	// teams mode uses the persistent (username, source) reservation below instead.
	limitUser := username
	if s.platform.store != nil {
		limitUser = ""
	}
	if err := s.rateLimiter.check(ip, limitUser); err != nil {
		slog.Default().WarnContext(ctx, "login attempt throttled",
			slog.String("ip", ip),
			slog.String("username", username),
		)
		return nil, err
	}

	// Teams mode shares attempt reservations through the control-plane database. The slot is taken
	// under its row lock before password work, so parallel guesses cannot all pass the threshold.
	if s.platform.store != nil {
		allowed, err := s.platform.store.ReserveAuthAttempt(ctx, attemptKey, s.clockNow(), policy)
		if err != nil {
			slog.Default().ErrorContext(ctx, "login attempt reservation failed", slog.String("err", err.Error()))
			return nil, status.Error(codes.Unavailable, "sign-in unavailable, try again")
		}
		if !allowed {
			return nil, status.Error(codes.ResourceExhausted, "too many attempts, please try again later")
		}
	}
	fail := func() (*auth.LoginResponse, error) {
		return nil, status.Error(codes.Unauthenticated, "not authenticated")
	}

	account, err := s.adminRepository.GetAccountWithPermissions(ctx, username)
	if err != nil {
		// Unknown username is an expected failed login (client 401), not a server
		// error — log at warn to keep it out of error dashboards. A genuine DB
		// failure still logs at error so ops can tell the two apart.
		if errors.Is(err, sql.ErrNoRows) {
			slog.Default().WarnContext(ctx, "login attempt for unknown username",
				slog.String("username", username),
			)
		} else {
			slog.Default().ErrorContext(ctx, "failed to get account by username",
				slog.String("username", username),
				slog.String("err", err.Error()),
			)
		}
		_ = s.pwhash.Validate(req.Password, s.masterHash)
		return fail()
	}

	// Teams mode: a linked team #1 admin's password is the control plane's (platform.go).
	hash, gen, owner, err := s.legacyCredentials(ctx, username, account.PasswordHash)
	if err != nil {
		return nil, err
	}
	err = s.pwhash.Validate(req.Password, hash)
	if err != nil {
		// Wrong password is also an expected failed login, not a server error.
		slog.Default().WarnContext(ctx, "login attempt with invalid password",
			slog.String("username", username),
		)
		return fail()
	}
	if s.platform.store != nil {
		if err := s.platform.store.ClearAuthAttempt(ctx, attemptKey); err != nil {
			slog.Default().ErrorContext(ctx, "clear login attempts failed", slog.String("err", err.Error()))
			return nil, status.Error(codes.Unavailable, "sign-in unavailable, try again")
		}
	}

	// A disabled account keeps a valid password but may not obtain new tokens.
	if account.Disabled {
		slog.Default().WarnContext(ctx, "login attempt for disabled account",
			slog.String("username", username),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	// Teams mode: super only for a team #1 owner now, whatever the mirror row still says.
	token, err := jwt.NewAdminToken(s.JwtAuth, s.jwtTTL, username,
		account.IsSuper && owner, rbac.EncodePermissions(account.EffectivePermissions()), s.issueOpts(gen))
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create jwt token",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	return &auth.LoginResponse{
		AuthToken: token,
	}, nil
}

// Create bootstraps a new super-admin account, gated by the master password.
// This is the bootstrap path: it always creates a full-access (super) account.
// Scoped accounts are created in-panel via AdminService, which is itself gated by
// the accounts permission a super-admin holds.
func (s *Server) Create(ctx context.Context, req *auth.CreateRequest) (*auth.CreateResponse, error) {

	// Gated by the master password, which has no username key — throttle per IP
	// to stop online guessing of the master password.
	ip := middleware.GetClientIP(ctx)
	if err := s.rateLimiter.check(ip, ""); err != nil {
		slog.Default().WarnContext(ctx, "admin create attempt throttled",
			slog.String("ip", ip),
		)
		return nil, err
	}

	err := s.pwhash.Validate(strings.TrimSpace(req.MasterPassword), s.masterHash)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to validate master password",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	if req.GetUser() == nil {
		return nil, status.Errorf(codes.InvalidArgument, "user is required")
	}

	username := strings.ToLower(req.User.Username)
	// The same door AddAccount (admin) closes: an account named after a ledger pseudo-actor
	// («system», «unknown») would read as the author of every background AI call in the spend
	// report. The bootstrap creates super accounts and must not open it either.
	if entity.AIActorIsReserved(username) {
		return nil, status.Errorf(codes.InvalidArgument, "this name is reserved for system activity")
	}

	pwHash, err := s.pwhash.HashPassword(req.User.Password)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to hash password",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	// Teams mode: the control-plane account first (refused when the handle is someone else's).
	var gen int64
	if s.creds != nil {
		if gen, err = s.linkTeamOneAccount(ctx, username, pwHash, true, viaBootstrap); err != nil {
			return nil, err
		}
	}

	// Bootstrap accounts are super-admins: full access, no per-section grants.
	token, err := jwt.NewAdminToken(s.JwtAuth, s.jwtTTL, username, true, nil, s.issueOpts(gen))
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to create jwt token",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	err = s.adminRepository.AddAccount(ctx, username, pwHash, true, nil)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to add admin",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	s.InvalidateAdminAccount(username)
	return &auth.CreateResponse{
		AuthToken: token,
	}, nil

}

// Delete deletes a user. Outside teams mode only: there an account is a team member and leaves by
// the team screen (the account guard, the last-owner rule, the membership with it), never by a
// master-password call on its admins row (Codex on #183, finding 4).
func (s *Server) Delete(ctx context.Context, req *auth.DeleteRequest) (*auth.DeleteResponse, error) {
	if s.creds != nil || s.teamsMode() {
		return nil, status.Error(codes.FailedPrecondition, "teams_mode")
	}
	// Gated by the master password (no per-account secret to guess) — throttle
	// per IP to stop online guessing of the master password.
	ip := middleware.GetClientIP(ctx)
	if err := s.rateLimiter.check(ip, ""); err != nil {
		slog.Default().WarnContext(ctx, "admin delete attempt throttled",
			slog.String("ip", ip),
		)
		return nil, err
	}

	err := s.pwhash.Validate(strings.TrimSpace(req.MasterPassword), s.masterHash)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to validate master password",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	username := strings.ToLower(req.Username)
	err = s.adminRepository.DeleteAdmin(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to delete admin",
			slog.String("username", username),
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to delete admin")
	}
	s.InvalidateAdminAccount(username)
	return &auth.DeleteResponse{}, nil
}

// ChangePassword changes the password of the user. It requires the old password or admin password provided.
// validateCurrentPassword accepts the master password or the given stored hash.
func (s *Server) validateCurrentPassword(ctx context.Context, current, stored string) error {
	if s.pwhash.Validate(current, s.masterHash) == nil {
		return nil
	}
	if err := s.pwhash.Validate(current, stored); err != nil {
		slog.Default().ErrorContext(ctx, "failed to validate current password",
			slog.String("err", err.Error()),
		)
		return status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	return nil
}

func (s *Server) ChangePassword(ctx context.Context, req *auth.ChangePasswordRequest) (*auth.ChangePasswordResponse, error) {
	username := strings.ToLower(req.Username)

	// Accepts either the account's current password or the master password, so
	// throttle per IP and per targeted username to stop guessing of either.
	ip := middleware.GetClientIP(ctx)
	if err := s.rateLimiter.check(ip, username); err != nil {
		slog.Default().WarnContext(ctx, "change password attempt throttled",
			slog.String("ip", ip),
			slog.String("username", username),
		)
		return nil, err
	}

	account, err := s.adminRepository.GetAccountWithPermissions(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to get account by username",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	if account.Disabled {
		slog.Default().WarnContext(ctx, "change password attempt for disabled account",
			slog.String("username", username),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	// Teams mode: the current password is checked against the control plane's hash inside its
	// locked write (changePasswordTeams); the tenant hash is only a mirror and may lag.
	teams := s.creds != nil
	if !teams {
		if err := s.validateCurrentPassword(ctx, req.CurrentPassword, account.PasswordHash); err != nil {
			return nil, err
		}
	}

	pwHashNew, err := s.pwhash.HashPassword(req.NewPassword)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to hash new password",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
	}

	// Teams mode: the control plane is authoritative (changePasswordTeams, platform.go); an
	// account with no platform user linked through team #1 is refused there.
	var gen int64
	if teams {
		if gen, err = s.changePasswordTeams(ctx, username, req.CurrentPassword, pwHashNew); err != nil {
			return nil, err
		}
	} else {
		err = s.adminRepository.ChangePassword(ctx, username, pwHashNew)
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to change password",
				slog.String("err", err.Error()),
			)
			return nil, status.Errorf(codes.Unauthenticated, "not authenticated")
		}
		s.InvalidateAdminAccount(username)
	}

	token, err := s.reissueAfterPassword(ctx, username, gen)
	if err != nil {
		return nil, err
	}
	return &auth.ChangePasswordResponse{
		AuthToken: token,
	}, nil
}

// reissueTries bounds reissueAfterPassword's re-reads when a rights change keeps landing between
// them.
const reissueTries = 3

// reissueAfterPassword mints the token a password change hands back, after the change committed:
// the account and its rights are read again now (an admin may have cut the person's sections while
// the change waited; the read before it is stale — Codex on #183, finding 1), and in teams mode the
// control plane's credential generation is read after them. A rights change writes the admins row
// before its transaction bumps the generation, so a generation still equal to the change's own
// means the rights read already holds every change it covers, and any later one bumps it and kills
// this token. A moved generation is read again with the rights (reissueTries); an account disabled
// meanwhile, or one no longer linked or live in team #1, gets no token. Super is the row's flag AND a
// team #1 owner now.
func (s *Server) reissueAfterPassword(ctx context.Context, username string, gen int64) (string, error) {
	refuse := func(why string) (string, error) {
		slog.Default().WarnContext(ctx, "change password: no token re-issued: "+why, slog.String("username", username))
		return "", status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	for range reissueTries {
		account, err := s.adminRepository.GetAccountWithPermissions(ctx, username)
		if err != nil {
			slog.Default().ErrorContext(ctx, "change password: re-read account", slog.String("err", err.Error()))
			return "", status.Errorf(codes.Unauthenticated, "not authenticated")
		}
		if account.Disabled {
			return refuse("account disabled")
		}
		super := account.IsSuper
		if s.creds != nil {
			c, linked, err := s.creds.TeamOneCredentials(ctx, username)
			if err != nil {
				slog.Default().ErrorContext(ctx, "change password: control plane re-read", slog.String("err", err.Error()))
				return "", status.Error(codes.Unavailable, "password changed, sign in again")
			}
			if !linked || c.Disabled {
				return refuse("no live team #1 membership")
			}
			if c.Gen != gen {
				gen = c.Gen
				continue
			}
			super = super && c.Owner
		}
		token, err := jwt.NewAdminToken(s.JwtAuth, s.jwtTTL, username,
			super, rbac.EncodePermissions(account.EffectivePermissions()), s.issueOpts(gen))
		if err != nil {
			slog.Default().ErrorContext(ctx, "failed to create jwt token", slog.String("err", err.Error()))
			return "", status.Errorf(codes.Unauthenticated, "not authenticated")
		}
		return token, nil
	}
	return refuse("rights kept changing")
}

// Error message struct
type errorMessage struct {
	Error string `json:"error"`
}

// WithAuth authenticates an admin request without authorizing it: the token verifies, its team
// resolves (teams mode) and its account is enabled. It guards /statusz and the grpc-gateway mount
// /api/admin — there the gateway calls the gRPC server over loopback, where
// UnaryAdminAuthInterceptor runs the whole chain (status, origin, session, feature, RBAC).
// In teams mode a console token passes only to the AI providers panel's six routes
// (consoleTokenToPanel); guard then runs the console chain on them.
func (s *Server) WithAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get(AuthMetadataKey), "Bearer ")
		// The AI providers panel is the console's (accounts-flow lane G): its console token passes
		// on to guard, which checks it whole. See consoleTokenToPanel.
		if s.consoleTokenToPanel(r, token) {
			next.ServeHTTP(w, r)
			return
		}
		if err := s.authenticate(r.Context(), token); err != nil {
			// Return a constant message to the (anonymous) caller; the raw jwx error
			// distinguishes expired vs bad-signature vs audience-mismatch and is an
			// oracle for probers. Keep the detail server-side.
			slog.Default().WarnContext(r.Context(), "auth request rejected", slog.String("err", err.Error()))
			w.Header().Set("Content-Type", "application/json")
			if status.Code(err) == codes.Unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusUnauthorized)
			}
			if err := json.NewEncoder(w).Encode(errorMessage{Error: "unauthorized"}); err != nil {
				slog.Default().Error("failed to encode auth error response", slog.String("err", err.Error()))
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authenticate is WithAuth's check: a legacy token (team #1) or, in teams mode, a team token whose
// team exists; then the account state in that team.
func (s *Server) authenticate(ctx context.Context, token string) error {
	claims, err := jwt.VerifyTeamToken(s.JwtAuth, token, s.jwtExpectations)
	if err != nil {
		return err
	}
	tid := int64(1)
	if !claims.Legacy {
		if !s.teamsMode() || claims.Audience != jwt.AudTeam {
			return status.Error(codes.Unauthenticated, "not a team token")
		}
		tid = claims.TeamID
	}
	team := tenant.Team{ID: tenant.TeamOneID, Slug: tenant.TeamOneSlug, Name: tenant.TeamOneName,
		Profile: tenant.ProfileAll, Status: tenant.StatusActive}
	if s.edge != nil {
		team, err = s.edge.TeamByID(ctx, tid)
		if err != nil {
			if errors.Is(err, tenant.ErrNotFound) {
				return status.Error(codes.Unauthenticated, "team not found")
			}
			return status.Error(codes.Unavailable, "team unavailable")
		}
		if team.Status == tenant.StatusDeleted {
			return status.Error(codes.Unauthenticated, "team deleted")
		}
		ctx = tenant.With(ctx, team)
	}
	_, err = s.teamAccess(ctx, team, token, claims)
	return err
}

// GetTokenMetadata returns the token from grpc metadata context.
func GetTokenMetadata(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", fmt.Errorf("missing metadata in context")
	}
	tokenHeaders := md.Get(AuthMetadataKey)
	if len(tokenHeaders) == 0 {
		return "", fmt.Errorf("missing auth header")
	}
	token := strings.TrimPrefix(tokenHeaders[0], "Bearer ")

	return token, nil
}

type adminContextKey string

const adminUsernameKey adminContextKey = "admin_username"

// GetAdminUsername returns the admin username from context (set by AdminAuthInterceptor).
// Returns empty string if not set (e.g. for non-admin or unauthenticated requests).
func GetAdminUsername(ctx context.Context) string {
	u, _ := ctx.Value(adminUsernameKey).(string)
	return u
}

// PutAdminUsername adds admin username to context.
func PutAdminUsername(ctx context.Context, username string) context.Context {
	return context.WithValue(ctx, adminUsernameKey, username)
}

// AdminAuthz is the authorization resolved from an admin JWT and stashed in
// context by the interceptor for handlers (e.g. GetCurrentAccount) to read.
// Legacy marks a pre-RBAC token, which is treated as full access. Super grants
// full access. Perms is the section→access map for scoped accounts.
type AdminAuthz struct {
	// Legacy marks a pre-RBAC token (no super claim) in teams mode OFF only: full non-super
	// access, as before teams. It is never set in teams mode, and it is not jwt.TeamClaims.Legacy
	// (a token without a team, which may well carry super / perms).
	Legacy bool
	Super  bool
	Perms  map[string]entity.AccessLevel
}

// FullAccess reports whether the authorization grants unrestricted access
// (super-admin or a legacy pre-RBAC token).
func (a AdminAuthz) FullAccess() bool { return a.Super || a.Legacy }

const adminAuthzKey adminContextKey = "admin_authz"

// GetAdminAuthz returns the admin authorization from context (set by the
// interceptor). ok is false on the non-admin / unauthenticated path.
func GetAdminAuthz(ctx context.Context) (AdminAuthz, bool) {
	a, ok := ctx.Value(adminAuthzKey).(AdminAuthz)
	return a, ok
}

func putAdminAuthz(ctx context.Context, a AdminAuthz) context.Context {
	return context.WithValue(ctx, adminAuthzKey, a)
}

// PutAdminAuthz stashes an authorization in ctx. The interceptor is the only production caller; it
// is exported so anything invoking an admin handler OUTSIDE the gRPC path (an in-process caller, a
// test) states its access explicitly — the handlers' costing checks fail closed on a context with
// no authorization, so a bare context is deliberately no longer full access.
func PutAdminAuthz(ctx context.Context, a AdminAuthz) context.Context {
	return putAdminAuthz(ctx, a)
}

const adminServicePrefix = rbac.MethodPrefix

// InvalidateAdminAccount evicts one account from the authentication caches. Admin account
// mutations call this after the database write succeeds, so the next request must read the new
// existence/disabled state instead of waiting for the normal cache window. The caches are keyed by
// (team, username); the account is evicted for every team, because the caller does not say which
// team's admins table it changed and a needless miss costs one lookup.
func (s *Server) InvalidateAdminAccount(username string) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return
	}
	s.adminStateMu.Lock()
	if s.adminStates == nil {
		s.adminStates = make(map[string]adminAccountStateEntry)
	}
	if s.adminStateGeneration == nil {
		s.adminStateGeneration = make(map[string]uint64)
	}
	for key := range s.adminStates {
		if accountKeyUser(key) == username {
			delete(s.adminStates, key)
			// Forget while the state mutex is held: a request arriving after invalidation cannot
			// join an older flight and receive the state that flight read before the mutation.
			s.adminStateFlight.Forget(key)
		}
	}
	s.adminStateFlight.Forget(username)
	// The generation is per username (all teams), so a lookup of any team that raced this
	// invalidation cannot put the old state back.
	s.adminStateGeneration[username]++
	s.adminStateMu.Unlock()
	s.adminIDs.Range(func(k, _ any) bool {
		if key, ok := k.(string); ok && accountKeyUser(key) == username {
			s.adminIDs.Delete(k)
		}
		return true
	})
}

// checkAdminAccountState verifies that a token subject still names an enabled account. Tokens
// without a subject predate account-backed admin auth (master/legacy) and remain valid.
//
// The state is per team: ctx carries the team whose admins table is read (tenant.With), and the
// cache key is (team, username) (accountKey).
func (s *Server) checkAdminAccountState(ctx context.Context, username string) error {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return nil
	}
	key := accountKey(ctx, username)
	if state, ok := s.cachedAdminAccountState(key); ok {
		return adminAccountStateError(state)
	}

	v, err, _ := s.adminStateFlight.Do(key, func() (any, error) {
		if state, ok := s.cachedAdminAccountState(key); ok {
			return state, nil
		}
		return s.lookupAdminAccountState(ctx, key, username)
	})
	if err != nil {
		return err
	}
	return adminAccountStateError(v.(adminAccountStateEntry))
}

func (s *Server) cachedAdminAccountState(key string) (adminAccountStateEntry, bool) {
	now := s.clockNow()
	s.adminStateMu.Lock()
	defer s.adminStateMu.Unlock()
	state, ok := s.adminStates[key]
	return state, ok && now.Before(state.expires)
}

func (s *Server) adminAccountStateSnapshot(key, username string) (adminAccountStateEntry, bool, uint64) {
	s.adminStateMu.Lock()
	defer s.adminStateMu.Unlock()
	state, ok := s.adminStates[key]
	return state, ok, s.adminStateGeneration[username]
}

func (s *Server) storeAdminAccountState(key, username string, generation uint64, state adminAccountStateEntry) bool {
	s.adminStateMu.Lock()
	defer s.adminStateMu.Unlock()
	if s.adminStateGeneration[username] != generation {
		return false
	}
	if s.adminStates == nil {
		s.adminStates = make(map[string]adminAccountStateEntry)
	}
	s.sweepAdminCachesLocked(s.clockNow())
	s.adminStates[key] = state
	return true
}

// sweepAdminCachesLocked forgets account states past their stale window (no longer usable even as a
// fallback) and admin ids past their TTL, when a sweep is due. Caller holds adminStateMu.
func (s *Server) sweepAdminCachesLocked(now time.Time) {
	if !s.adminSweep.Due(now, len(s.adminStates), adminCacheMax) {
		return
	}
	s.adminStates = ttlsweep.Sweep(s.adminStates, func(e adminAccountStateEntry) bool {
		return !now.Before(e.staleUntil) && !now.Before(e.expires)
	}, adminCacheMax)
	s.adminIDs.Range(func(k, v any) bool {
		if e, ok := v.(adminIDEntry); ok && !now.Before(e.expires) {
			s.adminIDs.CompareAndDelete(k, v)
		}
		return true
	})
}

func (s *Server) lookupAdminAccountState(ctx context.Context, key, username string) (adminAccountStateEntry, error) {
	previous, hadPrevious, generation := s.adminAccountStateSnapshot(key, username)
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminAccountLookupTimeout)
	defer cancel()

	account, err := s.adminRepository.GetAdminByUsername(lookupCtx, username)
	now := s.clockNow()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if hadPrevious && now.Before(previous.staleUntil) {
			previous.expires = now.Add(adminAccountStateRetryTTL)
			if previous.expires.After(previous.staleUntil) {
				previous.expires = previous.staleUntil
			}
			s.storeAdminAccountState(key, username, generation, previous)
			if previous.exists && !previous.disabled {
				slog.Default().WarnContext(ctx, "admin account state lookup failed; using recently verified state",
					slog.String("username", username),
					slog.String("err", err.Error()),
				)
			} else {
				slog.Default().WarnContext(ctx, "admin account state lookup failed; retaining recently verified denial",
					slog.String("username", username),
					slog.String("err", err.Error()),
				)
			}
			return previous, nil
		}
		slog.Default().ErrorContext(ctx, "admin account state lookup failed",
			slog.String("username", username),
			slog.String("err", err.Error()),
		)
		return adminAccountStateEntry{}, status.Error(codes.Unavailable, "authentication temporarily unavailable")
	}

	state := adminAccountStateEntry{
		exists:     err == nil && account != nil,
		disabled:   err == nil && account != nil && account.Disabled,
		expires:    now.Add(s.adminAccountStateTTL()),
		staleUntil: now.Add(s.adminAccountStateStaleWindow()),
	}
	stored := s.storeAdminAccountState(key, username, generation, state)
	if state.exists && stored {
		id := account.Id
		s.adminIDs.Store(key, adminIDEntry{id: &id, expires: now.Add(s.adminIDTTL)})
	}
	if !state.exists {
		slog.Default().WarnContext(ctx, "admin token subject no longer exists",
			slog.String("username", username),
		)
	} else if state.disabled {
		slog.Default().WarnContext(ctx, "admin token belongs to disabled account",
			slog.String("username", username),
		)
	}
	return state, nil
}

func (s *Server) adminAccountStateTTL() time.Duration {
	if s.adminStateTTL > 0 {
		return s.adminStateTTL
	}
	return adminAccountStateTTL
}

func (s *Server) adminAccountStateStaleWindow() time.Duration {
	if s.adminStateStaleTTL > 0 {
		return s.adminStateStaleTTL
	}
	return adminAccountStateStaleTTL
}

func adminAccountStateError(state adminAccountStateEntry) error {
	if !state.exists || state.disabled {
		return status.Error(codes.Unauthenticated, "unauthorized")
	}
	return nil
}

// adminIDFor returns username's admins.id for the AI actor, nil when it is not known. One lookup per
// username per adminIDCacheTTL: the answer is cached, and so is a failure (no such admin — a deleted
// account, a legacy token's subject — or a DB error), which is logged once per window instead of on
// every RPC. Never returns an error.
//
// CONCURRENT MISSES SHARE ONE LOOKUP (Codex A1 #4). The cache alone kept "one lookup, one warning"
// only for callers that came one after another: admin RPCs of one username that missed together each
// looked up, and each warned, before any of them stored. They now join one singleflight flight per
// username, and the flight re-checks the cache before it looks up (lookupAdminID).
//
// A request already cancelled on arrival asks nothing and gets nil; nothing is cached for it.
func (s *Server) adminIDFor(ctx context.Context, username string) *int {
	if s.adminRepository == nil {
		return nil
	}
	key := accountKey(ctx, username)
	if id, ok := s.cachedAdminID(key); ok {
		return id
	}
	if ctx.Err() != nil {
		return nil
	}
	v, _, _ := s.adminIDFlight.Do(key, func() (any, error) {
		return s.lookupAdminID(ctx, username), nil
	})
	return copyIntPtr(v.(*int))
}

// cachedAdminID is the cached answer for an accountKey while its window lasts.
func (s *Server) cachedAdminID(key string) (*int, bool) {
	v, ok := s.adminIDs.Load(key)
	if !ok {
		return nil, false
	}
	if e := v.(adminIDEntry); s.clockNow().Before(e.expires) {
		return copyIntPtr(e.id), true
	}
	return nil, false
}

// lookupAdminID is the body of one flight: the lookup — and its one warning — for username, stored
// for the window.
//
// THE CACHE IS CHECKED AGAIN FIRST. A caller that missed the cache an instant before the previous
// flight stored its answer starts a flight of its own once that one is gone; without this check it
// would look up (and warn) a second time in the same window.
//
// THE LOOKUP IS DETACHED FROM THE CALLER'S CANCELLATION (values kept, adminIDLookupTimeout bounds
// it). Its answer is shared by every caller in the flight and cached for the window, so it must not
// depend on the one request that happened to start it: a cancelled starter would otherwise hand all
// the others a nil id and cache that failure for five minutes.
func (s *Server) lookupAdminID(ctx context.Context, username string) *int {
	key := accountKey(ctx, username)
	if id, ok := s.cachedAdminID(key); ok {
		return id
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminIDLookupTimeout)
	defer cancel()
	var id *int
	admin, err := s.adminRepository.GetAdminByUsername(lookupCtx, username)
	switch {
	case err != nil:
		slog.Default().WarnContext(ctx, "ai actor: admin id lookup failed; AI ledger rows carry the username only",
			slog.String("username", username),
			slog.Duration("retry_after", s.adminIDTTL),
			slog.String("err", err.Error()),
		)
	case admin == nil:
		slog.Default().WarnContext(ctx, "ai actor: no admin row for the username; AI ledger rows carry the username only",
			slog.String("username", username),
			slog.Duration("retry_after", s.adminIDTTL),
		)
	default:
		v := admin.Id
		id = &v
	}
	s.adminIDs.Store(key, adminIDEntry{id: id, expires: s.clockNow().Add(s.adminIDTTL)})
	s.adminStateMu.Lock()
	s.sweepAdminCachesLocked(s.clockNow())
	s.adminStateMu.Unlock()
	return copyIntPtr(id)
}

func (s *Server) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
