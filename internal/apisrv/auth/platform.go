package auth

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauthflow"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// platformHandle is the control plane as the server sees it, and the identity service built on it
// (the platform RPCs). Zero = teams mode off.
type platformHandle struct {
	store *platformstore.Store
	cfg   platformstore.Config
	// svc is built once in SetPlatform; svcErr is why it could not be (the platform RPCs then
	// answer with it). StopRateLimiter closes svc.
	svc    *platformauth.Service
	svcErr error
	// oauthReg is the provider registry (nil-safe); oauthErr is why the OAUTH_* settings refuse
	// the boot; oauth serves the provider routes (oauth.go).
	oauthReg *oauth.Registry
	oauthErr error
	oauth    *oauthflow.Handler
}

// SetPlatform hands the server the control plane and the platform config (teams mode on) and builds
// the identity service on them. Not called with teams mode off. Call it after New, before serving.
func (s *Server) SetPlatform(st *platformstore.Store, cfg platformstore.Config) {
	s.platform = platformHandle{store: st, cfg: cfg}
	if st == nil {
		return
	}
	s.creds = st
	s.setupOAuth()
	s.platform.svc, s.platform.svcErr = s.newPlatformService()
	s.buildOAuthHandler()
}

// credentialPlane is the control plane's side of team #1 admin credentials (platformstore.Store in
// teams mode): authoritative for every team #1 admin linked to a platform user through team #1
// membership. nil = teams mode off (no control-plane call anywhere).
type credentialPlane interface {
	SetPasswordAndRevokeSessions(ctx context.Context, p platformstore.TeamOneChange) (platformstore.TeamOneChanged, error)
	ResetTeamOneByAdmin(ctx context.Context, g platformstore.AccountGuard, hash string, by platformstore.TeamOneSet, now time.Time) (platformstore.CredentialChange, error)
	TeamOneCredentials(ctx context.Context, handle string) (platformstore.TeamOneCred, bool, error)
	LinkTeamOneAdmin(ctx context.Context, handle, hash string, super bool, now time.Time) (platformstore.CredentialChange, error)
}

// The doors (audit «via») through which an admin of the panel sets another team #1 account's
// password: the accounts screen's reset, an account created over a handle already linked to team
// #1, and the master-password bootstrap doing the same.
const (
	viaAccountsReset  = "accounts_reset"
	viaAccountsCreate = "accounts_create"
	viaBootstrap      = "bootstrap"
	// viaMasterPassword: the old ChangePassword proved by the master password only — someone
	// else's hand on the account, signed in as no one.
	viaMasterPassword = "master_password"
)

// teamOneSet is who is setting a team #1 password through door via: the signed-in admin (none for
// the bootstrap), the request's IP, and the base domain of the letter's sign-in link.
func (s *Server) teamOneSet(ctx context.Context, via string) platformstore.TeamOneSet {
	by := platformstore.TeamOneSet{IP: middleware.GetClientIP(ctx), Via: via, Base: s.platform.cfg.BaseDomain}
	if via != viaBootstrap {
		by.ActorHandle = strings.ToLower(GetAdminUsername(ctx))
	}
	return by
}

// othersPasswordErr maps the refusals of a password set on someone else's account
// (platformstore.setOthersPasswordTx) the way the people screen's set maps them; nil for the rest.
func othersPasswordErr(ctx context.Context, username string, err error) error {
	switch {
	case errors.Is(err, platformstore.ErrTryAgain):
		return status.Error(codes.Aborted, "try_again")
	case errors.Is(err, platformstore.ErrMemberElsewhere):
		slog.Default().WarnContext(ctx, "team #1 password refused: the account is in another team or is an operator",
			slog.String("username", username))
		return status.Error(codes.FailedPrecondition, "other_team")
	case errors.Is(err, platformstore.ErrMemberPasswordCap):
		slog.Default().WarnContext(ctx, "team #1 password refused: hourly cap on this account",
			slog.String("username", username))
		return status.Error(codes.ResourceExhausted, "rate_limited")
	}
	return nil
}

// passwordMirrorAttempts bounds the retry of the tenant admins mirror after the control plane took
// the new hash.
const passwordMirrorAttempts = 3

// errNotLinked: a team #1 admin with no platform user linked through team #1 (its handle belongs to
// someone else on the platform). Its password cannot change in teams mode: the change could not
// reach its old tokens.
func errNotLinked() error {
	return status.Error(codes.FailedPrecondition, "account_not_linked")
}

// legacyCredentials is what the old /api/auth/login checks in teams mode: a linked team #1 admin's
// control-plane hash and generation (the tenant admins row is only a mirror and may lag). A row
// with no live team #1 membership behind it — no platform user in team #1, the membership or the
// account not active — does not sign in (Codex on #183, finding 8: a removal whose row disable
// failed must not leave a way in). Mode off: the tenant hash, no lookup.
func (s *Server) legacyCredentials(ctx context.Context, username, tenantHash string) (hash string, gen int64, owner bool, err error) {
	if s.creds == nil {
		return tenantHash, 0, true, nil
	}
	c, linked, err := s.creds.TeamOneCredentials(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "login: control plane lookup failed", slog.String("err", err.Error()))
		return "", 0, false, status.Error(codes.Unavailable, "sign-in unavailable, try again")
	}
	if !linked {
		slog.Default().WarnContext(ctx, "login attempt for an admins row with no team #1 member behind it",
			slog.String("username", username))
		return "", 0, false, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	if c.Disabled {
		slog.Default().WarnContext(ctx, "login attempt for an account disabled on the platform",
			slog.String("username", username))
		return "", 0, false, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	return c.Hash, c.Gen, c.Owner, nil
}

// legacySuper is the super claim of a re-issued legacy token in teams mode: the admins row's flag
// AND a team #1 owner now (Codex on #183, finding 5: a demotion commits before its mirror write; a
// failed mirror must not leave a super login). A failed lookup is not super, nor is a row with no
// team #1 member behind it.
func (s *Server) legacySuper(ctx context.Context, username string, rowSuper bool) bool {
	if !rowSuper || s.creds == nil {
		return rowSuper
	}
	c, linked, err := s.creds.TeamOneCredentials(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "token: control plane role lookup failed", slog.String("err", err.Error()))
		return false
	}
	return linked && !c.Disabled && c.Owner
}

// issueOpts is jwtIssueOpts plus the credential generation of a legacy team #1 token (claim cg,
// written only above 0, so mode off mints the same token as before).
func (s *Server) issueOpts(gen int64) *jwt.IssueOpts {
	o := s.jwtIssueOpts()
	if gen <= 0 {
		return o
	}
	if o == nil {
		return &jwt.IssueOpts{CredGen: gen}
	}
	c := *o
	c.CredGen = gen
	return &c
}

// writeTeamOnePassword is the old team #1 password change in teams mode
// (platformstore.SetPasswordAndRevokeSessions): the control plane's row (found through team #1
// membership, never by bare handle) is locked and prove judges the current password against ITS
// hash. The account's own password: hash, credential_gen + 1, sessions revoked, hand-offs expired,
// and with no email a team owner's mark lifted, one tx. Only the master password: the guarded set
// of someone else's password (another team or an operator refused, the hourly cap, the mark, the
// letter, the audit via master_password). The edge drops the revoked sessions and the cached
// generation; then the tenant admins mirror with a retry. The mirror is no longer a way in (Login
// checks the control plane), so a mirror that keeps failing is logged, not an error. Returns the
// new generation: a token handed back carries it.
func (s *Server) writeTeamOnePassword(ctx context.Context, username, hash string, prove func(string) platformstore.TeamOneProof) (int64, error) {
	c, err := s.creds.SetPasswordAndRevokeSessions(ctx, platformstore.TeamOneChange{Handle: username, Hash: hash, Prove: prove,
		Master: s.teamOneSet(ctx, viaMasterPassword), Now: time.Now().UTC()})
	if errors.Is(err, platformstore.ErrUserNotFound) {
		slog.Default().WarnContext(ctx, "password change refused: team #1 account has no linked platform user",
			slog.String("username", username))
		return 0, errNotLinked()
	}
	if errors.Is(err, platformstore.ErrNotMember) {
		slog.Default().WarnContext(ctx, "password change refused: the team #1 membership is not active",
			slog.String("username", username))
		return 0, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	if errors.Is(err, platformstore.ErrPasswordMismatch) {
		slog.Default().ErrorContext(ctx, "failed to validate current password",
			slog.String("err", err.Error()))
		return 0, status.Errorf(codes.Unauthenticated, "not authenticated")
	}
	if rerr := othersPasswordErr(ctx, username, err); rerr != nil {
		return 0, rerr
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "change password: control plane write failed, nothing changed",
			slog.String("username", username), slog.String("err", err.Error()))
		return 0, status.Error(codes.Unavailable, "password not changed, try again")
	}
	switch {
	case c.Master:
		slog.Default().WarnContext(ctx, "change password: proved by the master password, set as someone else's",
			slog.String("username", username))
	case c.Unmarked:
		slog.Default().InfoContext(ctx, "change password: own change lifted the team-set mark of an account with no email",
			slog.String("username", username))
	}
	s.dropRevokedCredentials(ctx, username, c.SIDs)
	s.mirrorTeamOnePassword(ctx, username, hash)
	return c.Gen, nil
}

// mirrorTeamOnePassword copies a committed hash onto the tenant admins row (3 attempts).
func (s *Server) mirrorTeamOnePassword(ctx context.Context, username, hash string) {
	var err error
	for attempt := 1; attempt <= passwordMirrorAttempts; attempt++ {
		if err = s.adminRepository.ChangePassword(ctx, username, hash); err == nil {
			s.InvalidateAdminAccount(username)
			return
		}
		if attempt == passwordMirrorAttempts {
			break
		}
		if werr := sleepCtx(ctx, time.Duration(attempt)*100*time.Millisecond); werr != nil {
			err = werr
			break
		}
	}
	s.InvalidateAdminAccount(username)
	slog.Default().ErrorContext(ctx, "change password: tenant mirror failed after retries; the control plane has the new hash",
		slog.String("username", username), slog.String("err", err.Error()))
}

// changePasswordTeams is ChangePassword in teams mode: the current password is judged by the
// control plane only, under its lock, the account's own first (a value that is the master
// password too is the person's own); the master password alone is someone else's hand.
func (s *Server) changePasswordTeams(ctx context.Context, username, current, hash string) (int64, error) {
	return s.writeTeamOnePassword(ctx, username, hash, func(stored string) platformstore.TeamOneProof {
		if s.pwhash.Validate(current, stored) == nil {
			return platformstore.TeamOneProofOwn
		}
		if s.masterHash != "" && s.pwhash.Validate(current, s.masterHash) == nil {
			return platformstore.TeamOneProofMaster
		}
		return platformstore.TeamOneProofNone
	})
}

// ResetTeamOnePassword is an admin resetting another team #1 account's password in teams mode
// (AdminService.ResetAccountPassword): one control-plane transaction checks g under the team lock
// (platformstore.ResetTeamOneByAdmin: the actor, an active membership, the creator guard) and makes
// the guarded set of someone else's password (another team or an operator refused, the hourly cap,
// the mark, the letter, the audit); then the edge drops the revoked sessions and the cached
// generation, and the tenant mirror follows. A guard refusal comes back unwrapped (a
// platformstore error, not a status) for the caller to map; nothing changed then. Only wired with
// teams mode on.
func (s *Server) ResetTeamOnePassword(ctx context.Context, g platformstore.AccountGuard, hash string) error {
	if s.creds == nil {
		return status.Error(codes.FailedPrecondition, "teams mode is off")
	}
	username := strings.ToLower(strings.TrimSpace(g.Handle))
	g.Handle = username
	c, err := s.creds.ResetTeamOneByAdmin(ctx, g, hash, s.teamOneSet(ctx, viaAccountsReset), time.Now().UTC())
	switch {
	case errors.Is(err, platformstore.ErrUserNotFound):
		slog.Default().WarnContext(ctx, "password reset refused: team #1 account has no linked platform user",
			slog.String("username", username))
		return errNotLinked()
	case errors.Is(err, platformstore.ErrNotOwner), errors.Is(err, platformstore.ErrNotMember),
		errors.Is(err, platformstore.ErrCreatorTarget), errors.Is(err, platformstore.ErrNoCreator),
		errors.Is(err, platformstore.ErrTeamNotFound):
		return err
	}
	if rerr := othersPasswordErr(ctx, username, err); rerr != nil {
		return rerr
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "password reset: control plane write failed, nothing changed",
			slog.String("username", username), slog.String("err", err.Error()))
		return status.Error(codes.Unavailable, "password not changed, try again")
	}
	s.dropRevokedCredentials(ctx, username, c.SIDs)
	s.mirrorTeamOnePassword(ctx, username, hash)
	return nil
}

// LinkTeamOneAccount gives a team #1 admin created in teams mode its control-plane account before
// the tenant row is written (AdminService.CreateAccount, the master-password bootstrap): a free
// handle gets a new platform user in team #1; a handle any platform user already has — one outside
// team #1, or a person once in it (removed, account deleted) — is refused with ALREADY_EXISTS and
// nothing changes: creating an account never sets an existing person's password. Returns the
// generation.
func (s *Server) LinkTeamOneAccount(ctx context.Context, username, hash string, super bool) (int64, error) {
	return s.linkTeamOneAccount(ctx, username, hash, super, viaAccountsCreate)
}

// linkTeamOneAccount is LinkTeamOneAccount through door via (the master-password bootstrap
// passes viaBootstrap: no admin is signed in).
func (s *Server) linkTeamOneAccount(ctx context.Context, username, hash string, super bool, via string) (int64, error) {
	if s.creds == nil {
		return 0, status.Error(codes.FailedPrecondition, "teams mode is off")
	}
	username = strings.ToLower(username)
	c, err := s.creds.LinkTeamOneAdmin(ctx, username, hash, super, time.Now().UTC())
	if errors.Is(err, platformstore.ErrHandleTaken) {
		slog.Default().WarnContext(ctx, "team #1 account refused: the handle belongs to an existing platform user",
			slog.String("username", username))
		return 0, status.Error(codes.AlreadyExists, "username_taken")
	}
	if rerr := othersPasswordErr(ctx, username, err); rerr != nil {
		return 0, rerr
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "team #1 account: control plane write failed",
			slog.String("username", username), slog.String("err", err.Error()))
		return 0, status.Error(codes.Unavailable, "account not created, try again")
	}
	s.dropRevokedCredentials(ctx, username, c.SIDs)
	return c.Gen, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
