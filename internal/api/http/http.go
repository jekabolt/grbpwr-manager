package httpapi

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"net/http"
	"net/url"
	"regexp"
	goruntime "runtime"
	"strings"
	"text/template"
	"time"

	chi "github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

	"log/slog"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/encoding/protojson"

	grpcSlog "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	grpcRecovery "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/recovery"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/admin"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/frontend"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/platform"
	"github.com/jekabolt/grbpwr-manager/internal/health"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/observability"
	"github.com/jekabolt/grbpwr-manager/internal/techcardarchive"
	"github.com/jekabolt/grbpwr-manager/internal/tenantbind"
	"github.com/jekabolt/grbpwr-manager/log"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_auth "github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	pb_frontend "github.com/jekabolt/grbpwr-manager/proto/gen/frontend"
)

var (
	//go:embed static
	fs embed.FS

	pages = map[string]string{
		"/": "static/swagger/index.html",
	}
)

// HealthChecker defines an interface for checking application health
type HealthChecker interface {
	CheckHealth(ctx context.Context) error
}

// DatabaseHealthChecker implements HealthChecker for database health checks
type DatabaseHealthChecker struct {
	pingFunc func(ctx context.Context) error
}

// NewDatabaseHealthChecker creates a new database health checker
func NewDatabaseHealthChecker(pingFunc func(ctx context.Context) error) *DatabaseHealthChecker {
	return &DatabaseHealthChecker{
		pingFunc: pingFunc,
	}
}

// CheckHealth checks database connectivity
func (d *DatabaseHealthChecker) CheckHealth(ctx context.Context) error {
	if d.pingFunc == nil {
		return fmt.Errorf("ping function not set")
	}
	return d.pingFunc(ctx)
}

// Config is the configuration for the http server
type Config struct {
	Port           string   `mapstructure:"port"`
	Address        string   `mapstructure:"address"`
	AllowedOrigins []string `mapstructure:"allowed_origins"`
	// AllowedOriginRegex (HTTP_ALLOWED_ORIGIN_REGEX) additionally admits origins matching one
	// anchored regular expression — the team hosts https://<slug>.lekalo.studio. Empty = off.
	// A regex that does not compile or is not anchored (^…$) refuses boot.
	AllowedOriginRegex string `mapstructure:"allowed_origin_regex"`
	// AllowDevOrigins, when true, additionally permits localhost/127.0.0.1 CORS
	// origins. It must stay false (unset) in prod/beta since CORS allows
	// credentials; enable it only for local development.
	AllowDevOrigins bool `mapstructure:"allow_dev_origins"`
	// BlockLocalOriginWrites: beta sets it false; prod leaves it at the safe default.
	// Ignored when AllowDevOrigins is true (a local backend serving a local client).
	BlockLocalOriginWrites bool   `mapstructure:"block_local_origin_writes"`
	CommitHash             string `mapstructure:"commit_hash"`
}

// HTTP server timeouts used to harden against slow-loris style DoS without
// breaking long-lived h2c gRPC streams / SSE or large media uploads.
const (
	// serverReadHeaderTimeout caps how long a client may take to send the
	// request headers before the connection is dropped.
	serverReadHeaderTimeout = 10 * time.Second
	// serverIdleTimeout reaps idle keep-alive connections.
	serverIdleTimeout = 120 * time.Second
	// serverMaxHeaderBytes bounds the size of request headers (1 MiB).
	serverMaxHeaderBytes = 1 << 20
)

// gRPC server limits and keepalive parameters.
//
// IMPORTANT: the grpc-gateway REST/JSON gateway connects to THIS gRPC server
// over loopback via grpc.Dial (see *JSONGateway funcs: insecure credentials, no
// client-side keepalive). The gateway's client connection is therefore long
// lived and mostly carries short unary RPCs (often with no active streams). The
// values below are chosen so neither that loopback connection nor long-lived
// frontend gRPC streams get throttled or force-closed:
//   - MaxConnectionAge / MaxConnectionAgeGrace are intentionally NOT set: a
//     bounded age would periodically GOAWAY+tear down the gateway's own loopback
//     connection (and any in-flight long stream) for no security benefit on a
//     trusted loopback peer.
//   - MaxConnectionIdle is generous (15m); when it fires the server sends GOAWAY
//     and grpc-go transparently reconnects on the next call, so it only reaps
//     genuinely idle/half-open peers.
//   - Enforcement uses PermitWithoutStream:true and a modest MinTime so a
//     well-behaved client that pings without active streams is never dropped.
const (
	// grpcMaxRecvMsgSize / grpcMaxSendMsgSize cap inbound/outbound messages for admin and
	// storefront RPCs. Admin media still needs the larger path.
	// Send must be set explicitly: the grpc-go default send cap is ~4MiB, which
	// would silently truncate large responses while recv allows 50MiB.
	grpcMaxRecvMsgSize = 50 * 1024 * 1024 // 50 MiB
	grpcMaxSendMsgSize = 50 * 1024 * 1024 // 50 MiB
	// AuthService carries only small credential and profile messages. It is dispatched to a
	// separate grpc.Server so its public methods cannot allocate the admin upload ceiling.
	grpcAuthMaxRecvMsgSize = 4 << 20 // 4 MiB
	grpcAuthMaxSendMsgSize = 4 << 20 // 4 MiB

	// grpcMaxConcurrentStreams bounds per-connection HTTP/2 stream fan-out so a
	// single client connection cannot exhaust server resources.
	grpcMaxConcurrentStreams = 1000

	// grpcKeepaliveMaxConnectionIdle reaps connections idle (no outstanding RPCs)
	// for this long by sending a GOAWAY; clients transparently reconnect.
	grpcKeepaliveMaxConnectionIdle = 15 * time.Minute
	// grpcKeepaliveTime is how long the server waits with no activity before
	// sending a keepalive ping to detect half-open connections.
	grpcKeepaliveTime = 1 * time.Minute
	// grpcKeepaliveTimeout is how long the server waits for a ping ack before
	// closing the connection.
	grpcKeepaliveTimeout = 20 * time.Second

	// grpcKeepaliveMinTime is the minimum interval a client must wait between
	// keepalive pings; paired with PermitWithoutStream:true so compliant clients
	// (including the loopback gateway) are never disconnected for pinging.
	grpcKeepaliveMinTime = 30 * time.Second
)

// WebhookHandler handles inbound webhook HTTP requests.
type WebhookHandler interface {
	HandleResendEvent(w http.ResponseWriter, r *http.Request)
	HandleListUnsubscribe(w http.ResponseWriter, r *http.Request)
	HandleCampaignListUnsubscribe(w http.ResponseWriter, r *http.Request)
}

// StripeWebhookHandler handles inbound Stripe webhook events (signature-verified).
type StripeWebhookHandler interface {
	HandleStripeEvent(w http.ResponseWriter, r *http.Request)
}

// AftershipWebhookHandler handles inbound AfterShip tracking webhook events (signature-verified).
type AftershipWebhookHandler interface {
	HandleAftershipEvent(w http.ResponseWriter, r *http.Request)
}

// Server is the http server
type Server struct {
	hs                      *http.Server
	gs                      *grpc.Server
	authGS                  *grpc.Server
	c                       *Config
	done                    chan struct{}
	healthChecker           HealthChecker
	webhookHandler          WebhookHandler
	patternAccessHandler    http.Handler
	patternViewerHandler    http.Handler
	runPackHandler          http.Handler
	fileUploadHandler       http.Handler
	filePreviewHandler      http.Handler
	fileProxyHandler        http.Handler
	tcArchiveUploadHandler  http.Handler
	directUploads           DirectUploadHandlers
	fileLinkHandler         http.Handler
	folderLinkHandler       http.Handler
	libraryFolderZipHandler http.Handler
	teamLogoHandler         http.Handler
	avatarHandler           http.Handler
	oauthHandler            http.Handler
	signupChallengeHandler  http.Handler // X6, platform_mail.go
	platformMailHandler     http.Handler // X6, platform_mail.go
	shopMailHandler         http.Handler // X18-L7, platform_mail.go
	stripeWebhookHandler    StripeWebhookHandler
	shopStripe              *ShopStripeHandlers // X18-L3, shop_stripe.go
	aftershipWebhookHandler AftershipWebhookHandler
	healthRegistry          *health.Registry
	tenantBinder            TenantBinder
	// fileURLs: signed urls of private team files (X13, file_urls.go); nil = off.
	fileURLs FileURLRewriter
	// teamFair: per-team shares of the pool and of heavy work (X15, teams_fair.go). nil = none.
	teamFair grpc.UnaryServerInterceptor
	// platformOn: PlatformService is registered (teams mode); /api/platform is mounted.
	platformOn bool
	// noShop: no storefront team on this installation (SetNoShop); teamShops: the storefront API
	// serves team shops all the same (SetTeamShops). See noshop.go.
	noShop    bool
	teamShops bool
	// budgetZone: the owner's AI budget zone, read live (SetBudgetZone); the console counts the
	// month of AI spend in it.
	budgetZone func() string
	// shopOrigin admits team shops' origins on /api/frontend (SetShopOrigins, X18); nil = none.
	shopOrigin func(origin string) bool
	// shopInvalidate drops a team's cached shop answers (SetShopInvalidator, X18); nil = none.
	shopInvalidate func(teamID int64)
}

// TenantBinder puts the request's team into its context at the edge (internal/tenantbind).
type TenantBinder interface {
	Unary() grpc.UnaryServerInterceptor
	Stream() grpc.StreamServerInterceptor
	Middleware(next http.Handler) http.Handler
}

// SetBudgetZone hands PlatformService the owner's budget zone (read on every call). Call before
// Start; unset = the default zone.
func (s *Server) SetBudgetZone(fn func() string) {
	s.budgetZone = fn
}

// SetShopOrigins admits the team shops' origins on the storefront API (X18 CORS). Call before
// Start; unset = the base CORS rules everywhere (teams mode off, today's behaviour).
func (s *Server) SetShopOrigins(allowed func(origin string) bool) {
	s.shopOrigin = allowed
}

// SetShopInvalidator hands the console the edge's shop cache drop (X18). Call before Start.
func (s *Server) SetShopInvalidator(fn func(teamID int64)) {
	s.shopInvalidate = fn
}

// The old wildcard CORS configuration can still include member subdomains.
// They only serve a redirect now. Reject actual requests and preflights before
// the configured CORS matcher can grant either one access.
func rejectRedirectOrigins(retired func(string) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if retired(r.Header.Get("Origin")) {
				w.Header().Add("Vary", "Origin")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// corsByPath runs front for /api/frontend and base for every other path.
func corsByPath(base, front func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		b, f := base(next), front(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p := r.URL.Path; p == "/api/frontend" || strings.HasPrefix(p, "/api/frontend/") {
				f.ServeHTTP(w, r)
				return
			}
			b.ServeHTTP(w, r)
		})
	}
}

// SetTenantBinder installs the edge team binder. Unset = requests carry no team (tests).
func (s *Server) SetTenantBinder(b TenantBinder) {
	s.tenantBinder = b
}

func (s *Server) tenantUnary() grpc.UnaryServerInterceptor {
	if s.tenantBinder == nil {
		return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			return h(ctx, req)
		}
	}
	return s.tenantBinder.Unary()
}

func (s *Server) tenantStream() grpc.StreamServerInterceptor {
	if s.tenantBinder == nil {
		return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			return h(srv, ss)
		}
	}
	return s.tenantBinder.Stream()
}

// stripForwardedHost drops a client X-Forwarded-Host. The grpc-gateway forwards that header (over
// r.Host) as x-forwarded-host, which the admin chain reads as the Host the request came to; left
// in, a client could present itself on another team's host. The upload routes read r.Host already.
func stripForwardedHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Forwarded-Host")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tenantMiddleware(next http.Handler) http.Handler {
	if s.tenantBinder == nil {
		return next
	}
	return s.tenantBinder.Middleware(next)
}

// New creates a new server
func New(config *Config) *Server {
	return &Server{
		c:    config,
		done: make(chan struct{}),
	}
}

// SetHealthChecker sets an optional health checker for readiness probes
func (s *Server) SetHealthChecker(checker HealthChecker) {
	s.healthChecker = checker
}

// SetPatternAccessHandler registers the tokenized pattern read endpoint (/api/p/{token}).
// Token-guarded, deliberately outside admin auth — <object>/<iframe>/QR consumers cannot
// send headers; mounted inside /api so CORS applies to the ?mode=json variant.
func (s *Server) SetPatternAccessHandler(h http.Handler) {
	s.patternAccessHandler = h
}

// SetFileUploadHandler registers the files-library multipart upload endpoint
// (POST /api/files/upload). Unlike the token-guarded pattern endpoints, this one
// IS authenticated — the caller is expected to pass it already wrapped in the
// admin authorization middleware. It lives outside the gateway mount because a
// file cannot ride inside a single gRPC message.
func (s *Server) SetFileUploadHandler(h http.Handler) {
	s.fileUploadHandler = h
}

// SetFilePreviewHandler registers the preview-replacement endpoint
// (POST /api/files/{id}/preview). Same posture as the upload above — already
// wrapped in admin authorization by the caller — but a far smaller body cap: it
// carries a thumbnail, not a file.
func (s *Server) SetFilePreviewHandler(h http.Handler) {
	s.filePreviewHandler = h
}

// SetFileProxyHandler registers the authenticated file proxy (GET /api/files/proxy?url=…): the
// bytes of a managed file for the admin client (the CDN sends no CORS headers). Already wrapped in
// admin authorization by the caller, like the upload above; which urls it reads is decided in
// bucket.OpenProxyObject (managed hosts, the caller's team prefix).
func (s *Server) SetFileProxyHandler(h http.Handler) {
	s.fileProxyHandler = h
}

// SetTechCardArchiveUploadHandler registers the tech-card archive import endpoint
// (POST /api/techcard-archive/upload). Same posture as the two above — already
// wrapped in admin authorization by the caller, outside the gateway because a
// 256 MiB ZIP cannot ride inside a gRPC message — and its own body cap, which is
// the format's number and not the files-library one.
func (s *Server) SetTechCardArchiveUploadHandler(h http.Handler) {
	s.tcArchiveUploadHandler = h
}

// DirectUploadHandlers are the four JSON routes of the direct upload (presign → the browser PUTs
// straight into the bucket → complete), the Safari-safe twin of the three multipart uploads above.
// Same posture: each handler arrives already wrapped in admin authorization by the caller. A nil
// handler leaves its route unmounted.
type DirectUploadHandlers struct {
	Presign                 http.Handler // POST /api/uploads/presign
	FileComplete            http.Handler // POST /api/files/upload-complete
	ContentImageComplete    http.Handler // POST /api/content/image-complete
	TechCardArchiveComplete http.Handler // POST /api/techcard-archive/upload-complete
}

// SetDirectUploadHandlers registers the direct-upload routes.
func (s *Server) SetDirectUploadHandlers(h DirectUploadHandlers) {
	s.directUploads = h
}

// SetPatternViewerHandler registers the card-level pattern viewer manifest endpoint
// (/api/pv/{token}) — the JSON the public viewer page behind printed tech-pack QR codes
// fetches. Same posture as /api/p: the token is the credential, no auth wrapper, and the
// SPA fetches cross-origin so it must sit inside the CORS'd /api group.
func (s *Server) SetPatternViewerHandler(h http.Handler) {
	s.patternViewerHandler = h
}

// SetRunPackHandler registers the public production-run pack manifest endpoint
// (/api/rp/{token}) — the JSON the cutting floor's phone fetches from the QR printed on a
// batch order. Same posture as /api/p and /api/pv: the token is the credential, no auth
// wrapper, inside the CORS'd /api group.
func (s *Server) SetRunPackHandler(h http.Handler) {
	s.runPackHandler = h
}

// SetFileLinkHandler registers the public library-file link endpoint (/api/f/{token}, Ф7) —
// the url a person OUTSIDE the company opens. Same posture as /api/p, /api/pv and /api/rp: the
// token is the credential, no auth wrapper, inside the CORS'd /api group.
//
// ОТ ДВУХ СОСЕДЕЙ ВЫШЕ ОН ОТЛИЧАЕТСЯ ОДНИМ: у файла есть уровень доступа, и маршрут обязан
// проверять его на строке файла, а не только поколение токена. Живой токен на файле, который
// вернули в `team`, обязан быть мёртв — см. internal/fileaccess.
func (s *Server) SetFileLinkHandler(h http.Handler) {
	s.fileLinkHandler = h
}

// SetFolderLinkHandler registers the public library-folder link endpoint (/api/fd/{token}, 0495):
// the folder's listing and its items, same posture as /api/f (the token is the credential).
func (s *Server) SetFolderLinkHandler(h http.Handler) {
	s.folderLinkHandler = h
}

// SetLibraryFolderZipHandler registers the signed folder download route (/api/lz/{token}).
// The token is the credential; the handler streams directly to the response.
func (s *Server) SetLibraryFolderZipHandler(h http.Handler) {
	s.libraryFolderZipHandler = h
}

// SetTeamLogoHandler registers the public team logo route (GET / HEAD /api/auth/team-logo/{slug},
// teams mode only): a plain handler next to the AuthService gateway mount, chi prefers its static
// segment over the mount's catch-all. Public like the address check; its body is a GET, so the
// /api/auth body limit does not concern it.
func (s *Server) SetTeamLogoHandler(h http.Handler) {
	s.teamLogoHandler = h
}

// SetAvatarHandler registers the public avatar route (GET / HEAD /api/auth/avatar/{sha256}, teams
// mode only), mounted the way the team logo route is.
func (s *Server) SetAvatarHandler(h http.Handler) {
	s.avatarHandler = h
}

// SetOAuthHandler mounts the provider sign-in routes at /api/auth/oauth (teams mode only, teams O
// §3): POST {provider}/start, GET google/callback, POST apple/callback. A mount of its own next to
// the AuthService gateway (chi prefers the longer prefix), so every method and path under it is the
// handler's answer, never the gateway's; it caps its own bodies (16 KiB) and is not team-bound.
func (s *Server) SetOAuthHandler(h http.Handler) {
	s.oauthHandler = h
}

// SetWebhookHandler registers the webhook handler for Resend and list-unsubscribe routes.
func (s *Server) SetWebhookHandler(h WebhookHandler) {
	s.webhookHandler = h
}

// SetStripeWebhookHandler registers the handler for Stripe webhook events.
func (s *Server) SetStripeWebhookHandler(h StripeWebhookHandler) {
	s.stripeWebhookHandler = h
}

// SetAftershipWebhookHandler registers the handler for AfterShip tracking webhook events.
func (s *Server) SetAftershipWebhookHandler(h AftershipWebhookHandler) {
	s.aftershipWebhookHandler = h
}

// SetHealthRegistry registers the operational-state registry surfaced by the
// admin-gated GET /statusz endpoint (DB pool, per-worker liveness, breakers,
// runtime). Optional: when unset, /statusz is not mounted.
func (s *Server) SetHealthRegistry(r *health.Registry) {
	s.healthRegistry = r
}

// Done returns a channel that is closed when gRPC server exits
func (s *Server) Done() <-chan struct{} {
	return s.done
}

// Shutdown gracefully drains in-flight requests and stops the listener. It must
// be called before the database is closed so handlers do not race against a
// closed connection pool. The drain is bounded by ctx.
//
// gRPC is served over h2c through the HTTP server (the main and auth grpc.Server ServeHTTP
// handlers), not via dedicated listeners, so draining the HTTP server is what finishes in-flight
// unary RPCs and closes the connections. We therefore drain s.hs first, then hard Stop both gRPC
// servers to release their resources — GracefulStop would block on keep-alive HTTP/2 connections
// that only close once s.hs has shut down.
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}

	var err error
	if s.hs != nil {
		// Returns http.ErrServerClosed from ListenAndServe, which closes s.done.
		err = s.hs.Shutdown(ctx)
	}
	if s.gs != nil {
		s.gs.Stop()
	}
	if s.authGS != nil {
		s.authGS.Stop()
	}
	return err
}

// corsDevOrigins are localhost/loopback origins permitted ONLY when dev origins
// are explicitly enabled (allowDevOrigins). They must never be present in prod,
// since AllowCredentials is true.
var corsDevOrigins = []string{
	"http://localhost*",
	"http://127.0.0.1*",
}

// corsMiddleware builds the CORS handler. Because AllowCredentials is true, the
// set of allowed origins is an EXPLICIT allowlist of the real prod/beta
// frontends supplied via HTTP_ALLOWED_ORIGINS (e.g. https://grbpwr.com,
// https://admin.grbpwr.com and their beta.* counterparts). The previous broad
// credentialed wildcards (https://*.vercel.app, https://*.github.io) are removed:
// they let any attacker-controlled *.vercel.app / *.github.io deployment make
// credentialed cross-origin calls. Localhost dev origins are gated behind
// allowDevOrigins (env-driven; off in prod) so they never widen the prod surface.
// maxJSONBodyBytes caps frontend/auth JSON request bodies. The grpc-gateway
// marshaler buffers the whole body into memory before the loopback gRPC hop, so an
// unbounded body is a memory-exhaustion / JSON-bomb vector. Admin is capped higher
// (maxAdminJSONBodyBytes) because it carries base64 media uploads.
const maxJSONBodyBytes = 4 << 20 // 4 MB

// maxAdminJSONBodyBytes caps admin REST/JSON request bodies. Admin media uploads carry
// raw bytes base64-encoded in the JSON body (proto `bytes` over grpc-gateway), which
// inflates the largest raw payload — video, maxVideoPayloadBytes = 50 MiB — by ~4/3 to
// ~66.7 MiB on the wire. The cap must therefore sit above that expanded size, so it is
// deliberately larger than grpcMaxRecvMsgSize (which bounds the post-base64-decode gRPC
// hop, not the JSON body). Reusing grpcMaxRecvMsgSize here would silently reject any
// video over ~37.5 MiB (= 50 MiB × 3/4) before it reached the handler.
const maxAdminJSONBodyBytes = 72 << 20 // 72 MiB (base64 of a 50 MiB video ≈ 66.7 MiB + JSON envelope)

// maxFileUploadBodyBytes caps a files-library upload. It is NOT related to the
// admin-JSON cap above: that one exists because base64 inflates a payload inside
// a gRPC message, whereas this is a raw multipart stream that never expands.
//
// 95 MiB is chosen to sit just under the request-body ceiling the platform in
// front of the app is believed to impose (~100 MB on DigitalOcean App Platform —
// NOT verified, and worth verifying with a real large file before relying on it).
// Being the smaller of the two limits matters: our own limit produces a clean 413
// with a message, whereas the platform's produces a truncated body, which reaches
// the handler as an unexpected EOF and needs its own log line to be told apart
// from a person closing the tab.
//
// Files above this go through presigned PUT straight to the bucket — which needs
// a CORS policy on the bucket that only its owner can set, hence not in this pass.
const maxFileUploadBodyBytes = 95 << 20 // 95 MiB

// maxFilePreviewBodyBytes caps a preview replacement. Deliberately NOT the upload
// cap: this body carries one thumbnail (bounded at 2 MiB by the handler itself)
// and nothing else, so the 95 MiB ceiling would be 47× more room than the
// endpoint can ever legitimately use — and the extra room is the whole cost of an
// unauthenticated flood. 4 MiB is the 2 MiB payload plus multipart headroom.
const maxFilePreviewBodyBytes = 4 << 20 // 4 MiB

// maxImportArchiveBodyBytes caps an uploaded tech-card archive. It is READ FROM THE
// FORMAT rather than typed here: techcardarchive.MaxUploadedArchiveBytes is the same
// constant the bucket's own capReader enforces on the way into the object, so the two
// checks can never answer differently about one body. A second number spelled out here
// is how "is this archive too big" acquires two answers, and the loser is whichever
// check happens to run second.
//
// It sits ABOVE the files-library cap and that is deliberate: an export of a card with
// video is legitimately hundreds of megabytes, and the archive route is authenticated
// behind tech_cards:write rather than open. Nothing about this number belongs to the
// files-library upload, whose 95 MiB stays exactly where it is.
const maxImportArchiveBodyBytes = techcardarchive.MaxUploadedArchiveBytes // 256 MiB

// limitBody caps the request body via http.MaxBytesReader, so an oversized body is
// rejected instead of being fully buffered by the JSON gateway.
func limitBody(max int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, max)
			next.ServeHTTP(w, r)
		})
	}
}

func localDevWriteGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStateChangingMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}

		sourceURL := r.Header.Get("Origin")
		if sourceURL == "" {
			sourceURL = r.Header.Get("Referer")
		}
		if !isLocalDevURL(sourceURL) {
			next.ServeHTTP(w, r)
			return
		}

		// This is a dev-safety fence, not authentication or authorization.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		if err := json.NewEncoder(w).Encode(map[string]string{
			"error": "local development origins cannot modify this backend",
		}); err != nil {
			slog.Default().ErrorContext(r.Context(), "failed to write local development origin error",
				slog.String("err", err.Error()),
			)
		}
	})
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func isLocalDevURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) {
		return false
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return host == "localhost" ||
		host == "127.0.0.1" ||
		host == "::1" ||
		strings.HasSuffix(host, ".localhost")
}

func corsMiddleware(allowedOrigins []string, allowDevOrigins bool) func(http.Handler) http.Handler {
	mw, err := buildCORS(allowedOrigins, allowDevOrigins, "")
	if err != nil {
		// Unreachable: only a regex can fail and none is given.
		panic(err)
	}
	return mw
}

// corsAllowedHeaders: Grpc-Metadata-X-Team carries the team slug of the sign-in / account calls
// from a team host (teams §6). A function, not a package var (tenantgate G4).
func corsAllowedHeaders() []string {
	return []string{"Content-Type", "Authorization", "X-Requested-With", "Accept",
		"Grpc-Metadata-Authorization", "Grpc-Metadata-X-Team", "Origin",
		// The shop a storefront call is for (X18): plain, or as gRPC metadata.
		"X-Shop-Host", "Grpc-Metadata-X-Shop-Host",
		// The sign-up bot check (X6): the solved challenge and the honeypot.
		"Grpc-Metadata-X-Signup-Proof", "Grpc-Metadata-X-Signup-Trap"}
}

// compileOriginRegex checks HTTP_ALLOWED_ORIGIN_REGEX: empty is off; otherwise it must be anchored
// at both ends (an unanchored pattern such as lekalo\.studio would admit lekalo.studio.evil.com)
// and compile.
func compileOriginRegex(expr string) (*regexp.Regexp, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, nil
	}
	if !strings.HasPrefix(expr, "^") || !strings.HasSuffix(expr, "$") {
		return nil, fmt.Errorf("http: allowed origin regex %q must be anchored with ^ and $", expr)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("http: allowed origin regex %q: %w", expr, err)
	}
	return re, nil
}

// buildCORS builds the CORS handler. With no regex it is exactly the allowlist handler it always
// was. With a regex one AllowOriginFunc answers — go-chi/cors ignores AllowedOrigins once a func is
// set — as the exact list (with its wildcards) OR the dev prefixes OR the regex.
func buildCORS(allowedOrigins []string, allowDevOrigins bool, originRegex string) (func(http.Handler) http.Handler, error) {
	return buildCORSWith(allowedOrigins, allowDevOrigins, originRegex, nil)
}

// buildCORSWith is buildCORS that also admits every origin extra admits (the team shops of the
// storefront API, X18). nil extra = buildCORS.
func buildCORSWith(allowedOrigins []string, allowDevOrigins bool, originRegex string, extra func(string) bool) (func(http.Handler) http.Handler, error) {
	re, err := compileOriginRegex(originRegex)
	if err != nil {
		return nil, err
	}
	origins := make([]string, 0, len(allowedOrigins)+len(corsDevOrigins))

	// Configured prod/beta frontends (HTTP_ALLOWED_ORIGINS) are the source of truth.
	origins = append(origins, allowedOrigins...)

	if allowDevOrigins {
		origins = append(origins, corsDevOrigins...)
	}

	opts := cors.Options{
		AllowedOrigins:   origins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"},
		AllowedHeaders:   corsAllowedHeaders(),
		ExposedHeaders:   []string{"Content-Length", "X-Request-Id"},
		AllowCredentials: true,
		MaxAge:           3600,
	}
	switch {
	case extra != nil:
		list := originMatcher(origins)
		opts.AllowedOrigins = nil
		opts.AllowOriginFunc = func(_ *http.Request, origin string) bool {
			return (len(origins) > 0 && list(origin)) || (re != nil && re.MatchString(strings.ToLower(origin))) || extra(origin)
		}
	case re != nil:
		list := originMatcher(origins)
		opts.AllowedOrigins = nil
		opts.AllowOriginFunc = func(_ *http.Request, origin string) bool {
			return list(origin) || re.MatchString(strings.ToLower(origin))
		}
	case len(origins) == 0:
		// Fail closed. go-chi treats an empty AllowedOrigins as "allow all", which
		// with AllowCredentials=true degrades a strict credentialed allowlist to
		// allow-all when HTTP_ALLOWED_ORIGINS is empty/typo'd and dev origins are off.
		// Reject every cross-origin request instead.
		opts.AllowedOrigins = nil
		opts.AllowOriginFunc = func(_ *http.Request, _ string) bool { return false }
	}
	return cors.Handler(opts), nil
}

// originMatcher matches an origin against an AllowedOrigins list the way go-chi/cors does: case
// insensitive, "*" = any, one "*" inside an entry = prefix + suffix.
func originMatcher(list []string) func(string) bool {
	type wildcard struct{ prefix, suffix string }
	exact := map[string]bool{}
	var wild []wildcard
	all := false
	for _, o := range list {
		o = strings.ToLower(o)
		switch i := strings.IndexByte(o, '*'); {
		case o == "*":
			all = true
		case i >= 0:
			wild = append(wild, wildcard{o[:i], o[i+1:]})
		default:
			exact[o] = true
		}
	}
	return func(origin string) bool {
		if all {
			return true
		}
		origin = strings.ToLower(origin)
		if exact[origin] {
			return true
		}
		for _, w := range wild {
			if len(origin) >= len(w.prefix)+len(w.suffix) && strings.HasPrefix(origin, w.prefix) && strings.HasSuffix(origin, w.suffix) {
				return true
			}
		}
		return false
	}
}

func (s *Server) setupHTTPAPI(ctx context.Context, auth *auth.Server) (http.Handler, error) {

	r := chi.NewRouter()
	// App-level panic recovery for the non-gRPC HTTP surface (webhooks, /statusz,
	// swagger, fileserver, REST gateway). The gRPC interceptor chain covers only the
	// gRPC path; without this a panic in a chi handler drops the connection with no
	// slog stack and no clean 500. Placed at the root so it wraps every route.
	if observability.Enabled() {
		// Outermost, so the recover below and every handler see the request's Sentry hub.
		r.Use(observability.HTTPMiddleware)
	}
	r.Use(middleware.Recover)
	r.Use(stripForwardedHost)
	// Team of the request (wave 1: team #1 on everything) before any handler touches the store.
	r.Use(s.tenantMiddleware)

	adminHandler, err := s.adminJSONGateway(ctx)
	if err != nil {
		return nil, err
	}
	var frontendHandler http.Handler = http.HandlerFunc(noShopHTTP)
	if !s.storefrontOff() {
		if frontendHandler, err = s.frontendJSONGateway(ctx); err != nil {
			return nil, err
		}
	}
	authHandler, err := s.authJSONGateway(ctx)
	if err != nil {
		return nil, err
	}
	var platformHandler http.Handler
	if s.platformOn {
		if platformHandler, err = s.platformJSONGateway(ctx); err != nil {
			return nil, err
		}
	}

	// Liveness probe - indicates the container is running
	// Simple check that the server is alive and responding
	r.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("OK")); err != nil {
			slog.Default().Error("failed to write livez response", slog.String("err", err.Error()))
		}
	})

	// Readiness probe - indicates the container is ready to accept traffic
	// Can check dependencies like database connectivity
	r.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		if s.healthChecker != nil {
			if err := s.healthChecker.CheckHealth(ctx); err != nil {
				slog.Default().WarnContext(ctx, "readiness check failed",
					slog.String("error", err.Error()),
				)
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, err := w.Write([]byte(fmt.Sprintf("NOT READY: %v", err))); err != nil {
					slog.Default().Error("failed to write readyz error response", slog.String("err", err.Error()))
				}
				return
			}
		}

		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("OK")); err != nil {
			slog.Default().Error("failed to write readyz response", slog.String("err", err.Error()))
		}
	})

	// Health check endpoint - backward compatibility
	// Alias to liveness check for simple health monitoring
	r.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("OK")); err != nil {
			slog.Default().Error("failed to write health response", slog.String("err", err.Error()))
		}
	})

	// Operational status endpoint. Unlike /livez and /readyz this exposes internal
	// state (DB pool, per-worker liveness, circuit-breaker state, runtime), so it
	// is gated behind the same admin JWT auth the admin REST surface uses
	// (auth.WithStatuszAuthz: WithAuth in mode OFF, team #1 admin chain in teams mode). It is read-only and never affects readiness — a stale
	// worker shows up here but does NOT make /readyz fail (which would trigger
	// restart loops). Only mounted when a health registry has been registered.
	if s.healthRegistry != nil {
		r.Method(http.MethodGet, "/statusz", auth.WithStatuszAuthz(http.HandlerFunc(s.handleStatusz)))
	}

	// handle static swagger at root
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Only serve swagger for root path, not for other paths
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		page, ok := pages[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tpl, err := template.ParseFS(fs, page)
		if err != nil {
			slog.Default().ErrorContext(ctx, "get swagger template error",
				slog.String("error", err.Error()),
			)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		if err := tpl.Execute(w, nil); err != nil {
			slog.Default().ErrorContext(ctx, "failed to execute swagger template",
				slog.String("err", err.Error()),
			)
			return
		}
	})

	// Apply CORS middleware only to API routes
	r.Route("/api", func(r chi.Router) {
		if b, ok := s.tenantBinder.(*tenantbind.Binder); ok {
			r.Use(rejectRedirectOrigins(b.RedirectOnlyOrigin))
		}
		corsMW, err := buildCORS(s.c.AllowedOrigins, s.c.AllowDevOrigins, s.c.AllowedOriginRegex)
		if err != nil {
			// Start validated the regex before listening; this cannot fail there.
			panic(err)
		}
		// The storefront API also admits the team shops' origins (X18); every other route keeps the
		// base rules. Teams mode off (no shop origins) it is the base handler everywhere.
		if s.shopOrigin != nil {
			frontCORS, err := buildCORSWith(s.c.AllowedOrigins, s.c.AllowDevOrigins, s.c.AllowedOriginRegex, s.shopOrigin)
			if err != nil {
				panic(err)
			}
			r.Use(corsByPath(corsMW, frontCORS))
		} else {
			r.Use(corsMW)
		}
		if s.c.BlockLocalOriginWrites && !s.c.AllowDevOrigins {
			r.Use(localDevWriteGuard)
		}
		// Admin carries base64-encoded media uploads, so it gets a cap sized for the
		// base64-expanded video payload (see maxAdminJSONBodyBytes); frontend/auth JSON
		// is bounded tightly.
		r.With(limitBody(maxAdminJSONBodyBytes)).Mount("/admin", auth.WithAuth(adminHandler))
		r.With(limitBody(maxJSONBodyBytes)).Mount("/frontend", frontendHandler)
		r.With(limitBody(maxJSONBodyBytes)).Mount("/auth", authHandler)
		// The public team logo (teams mode): HEAD too, so a probe gets the same 404 as GET.
		if s.teamLogoHandler != nil {
			r.Method(http.MethodGet, "/auth/team-logo/{slug}", s.teamLogoHandler)
			r.Method(http.MethodHead, "/auth/team-logo/{slug}", s.teamLogoHandler)
		}
		// The public avatar (teams mode), content-addressed by its sha256.
		if s.avatarHandler != nil {
			r.Method(http.MethodGet, "/auth/avatar/{sha}", s.avatarHandler)
			r.Method(http.MethodHead, "/auth/avatar/{sha}", s.avatarHandler)
		}
		// Provider sign-in (teams mode): the start and the two callbacks.
		if s.oauthHandler != nil {
			r.Mount("/auth/oauth", s.oauthHandler)
		}
		s.mountShopStripeCallback(r)
		// The sign-up proof-of-work challenge (teams mode, X6): a GET with no body.
		if s.signupChallengeHandler != nil {
			r.Method(http.MethodGet, "/auth/signup-challenge", s.signupChallengeHandler)
		}
		// The operator console (teams mode only): PlatformService over the gateway; the gRPC
		// interceptor checks the console token on the loopback hop.
		if platformHandler != nil {
			r.With(limitBody(maxJSONBodyBytes)).Mount("/platform", platformHandler)
		}
		// Tokenized pattern reads: the token IS the credential (rate-limited, audited,
		// epoch-revocable server-side), so no auth wrapper — QR codes and <object>
		// embeds cannot send Authorization headers.
		if s.patternAccessHandler != nil {
			r.Method(http.MethodGet, "/p/{token}", s.patternAccessHandler)
			// HEAD too, or chi answers it 405 — the one response that would not be the
			// uniform 404 every other rejection returns.
			r.Method(http.MethodHead, "/p/{token}", s.patternAccessHandler)
		}
		// Card-level viewer manifest (/api/pv/{token}, scope 'c') — same token-guarded
		// posture as /p above, including the HEAD mount for the uniform-404 property.
		if s.patternViewerHandler != nil {
			r.Method(http.MethodGet, "/pv/{token}", s.patternViewerHandler)
			r.Method(http.MethodHead, "/pv/{token}", s.patternViewerHandler)
		}
		// Run pack manifest (/api/rp/{token}, scope 'r') — the batch order the cutting floor
		// opens from paper. Same token-guarded posture as /p and /pv above, HEAD mount
		// included so a probe cannot tell a wrong method from a wrong token.
		if s.runPackHandler != nil {
			r.Method(http.MethodGet, "/rp/{token}", s.runPackHandler)
			r.Method(http.MethodHead, "/rp/{token}", s.runPackHandler)
		}
		// Public library-file link (/api/f/{token}, scope 'f'). ДВУХБУКВЕННЫХ СОСЕДЕЙ НЕ
		// ШАДОУИТ: /p, /pv, /rp и /f — четыре разных литеральных сегмента, chi разбирает их
		// как дерево, а не как список префиксов. HEAD монтируется вместе с GET, иначе chi
		// ответил бы на него 405 — единственный ответ, который отличался бы от одинакового
		// 404 всех прочих отказов и тем самым подтверждал бы существование пути.
		if s.fileLinkHandler != nil {
			r.Method(http.MethodGet, "/f/{token}", s.fileLinkHandler)
			r.Method(http.MethodHead, "/f/{token}", s.fileLinkHandler)
		}
		// Public library-folder link (/api/fd/{token}, scope 'd'); items by query param, so the
		// token stays the single segment the tenant edge reads.
		if s.folderLinkHandler != nil {
			r.Method(http.MethodGet, "/fd/{token}", s.folderLinkHandler)
			r.Method(http.MethodHead, "/fd/{token}", s.folderLinkHandler)
		}
		// Folder ZIP download (/api/lz/{token}) is GET-only: unlike the other public links its
		// response is a streamed archive, and a HEAD would misleadingly promise a body length.
		if s.libraryFolderZipHandler != nil {
			r.Method(http.MethodGet, "/lz/{token}", s.libraryFolderZipHandler)
		}
		// Files-library upload. Its own body cap, deliberately NOT the admin-JSON one:
		// that limit is sized for base64-expanded media inside a gRPC message, and this
		// is a raw stream with entirely different economics. The handler arrives already
		// wrapped in admin authorization (app wiring) — the interceptor that guards every
		// gRPC method has no reach here.
		if s.fileUploadHandler != nil {
			r.With(limitBody(maxFileUploadBodyBytes)).
				Method(http.MethodPost, "/files/upload", s.fileUploadHandler)
		}
		// Preview replacement ("построить превью заново"). Same authorization
		// wrapping as the upload, its own body cap: one thumbnail has nothing to do
		// with the 95 MiB a file may need.
		if s.filePreviewHandler != nil {
			r.With(limitBody(maxFilePreviewBodyBytes)).
				Method(http.MethodPost, "/files/{id}/preview", s.filePreviewHandler)
		}
		// Authenticated file proxy (lane V1): a GET with no body; the response is capped in the
		// bucket (MaxProxyObjectBytes), not here.
		if s.fileProxyHandler != nil {
			r.With(limitBody(maxFilePreviewBodyBytes)).
				Method(http.MethodGet, "/files/proxy", s.fileProxyHandler)
		}
		// Tech-card archive import. Its own body cap and DELIBERATELY NOT the files-library
		// one: 95 MiB is a guess about a platform ceiling, while 256 MiB is a number the
		// FORMAT states (FORMAT.md §1.3) and the bucket enforces a second time on the same
		// constant. Sharing the file cap would mean an archive refused by a limit that has
		// nothing to do with archives — and moving the file cap to fit would change the
		// files-library route, which this feature must not touch.
		if s.tcArchiveUploadHandler != nil {
			r.With(limitBody(maxImportArchiveBodyBytes)).
				Method(http.MethodPost, "/techcard-archive/upload", s.tcArchiveUploadHandler)
		}
		// Direct upload: small JSON bodies only (a token, a name, topics, at most one preview) —
		// the file itself goes from the browser straight into the bucket.
		for _, d := range []struct {
			path string
			h    http.Handler
		}{
			{"/uploads/presign", s.directUploads.Presign},
			{"/files/upload-complete", s.directUploads.FileComplete},
			{"/content/image-complete", s.directUploads.ContentImageComplete},
			{"/techcard-archive/upload-complete", s.directUploads.TechCardArchiveComplete},
		} {
			if d.h != nil {
				r.With(limitBody(maxJSONBodyBytes)).Method(http.MethodPost, d.path, d.h)
			}
		}
	})

	// Webhook routes — no CORS, no auth. Must accept POST from external services.
	// The platform letters' delivery events (X6) are teams-mode, not shop: a static route chi prefers
	// over the no-shop catch-all below; authenticated by its Svix signature only.
	if s.platformMailHandler != nil {
		r.Method(http.MethodPost, "/api/webhooks/platform-mail", s.platformMailHandler)
	}
	// The team shops' letters over their own Resend account (X18-L7): same rules as platform-mail.
	if s.shopMailHandler != nil {
		r.Method(http.MethodPost, "/api/webhooks/shop-mail", s.shopMailHandler)
	}
	// No shop: every webhook path answers the fixed 503 instead, but the team shops' Stripe webhooks
	// (static routes chi prefers over the catch-all) when team shops are served.
	if s.noShop {
		if s.teamShops {
			s.mountShopStripeWebhooks(r)
		}
		r.HandleFunc("/api/webhooks/*", noShopHTTP)
	} else {
		s.mountShopWebhooks(r)
	}

	r.Mount("/", http.FileServer(http.FS(fs)))

	return r, nil
}

// newAdminJSONMarshaler — JSON-маршалер admin-гейтвея. ЕДИНСТВЕННОЕ место, где он собирается:
// его берёт и мукс (newAdminServeMux ниже), и тест marshaler_test.go — не копией опций, а этим же
// конструктором, иначе тест доказывал бы строгость выдуманной конфигурации, а не работающей.
//
// ЗАЧЕМ. По умолчанию grpc-gateway v2.21.0 ставит на мукс protojson с DiscardUnknown: true
// (runtime/marshaler_registry.go, defaultMarshaler). Это значит, что незнакомое ПОЛЕ и незнакомое
// ИМЯ ЧЛЕНА ENUM в теле запроса выбрасываются БЕЗ ОШИБКИ: сервер отвечает 200, а присланного
// значения в сообщении просто нет. Так и случился инцидент Ж7 — владелец получил
// «operation_type: required» на заполненном поле, а 32 поля шага тех-карты уехали в никуда молча:
// строка операции пишется полной заменой, и то, что транспорт съел, стёрлось и в базе. Обмен на
// громкий 400 с ИМЕНЕМ ВИНОВНИКА в теле — это и есть смысл правки: «сломаться можно, исчезнуть
// нельзя».
//
// ПОЧЕМУ ТОЛЬКО ADMIN. У витрины и у auth свои отдельные муксы (frontendJSONGateway /
// authJSONGateway ниже) — они этой строгости НЕ получают намеренно: публичный клиент витрины
// обновляется не нами и не синхронно, и 400 на лишнем поле там был бы отказом в обслуживании, а не
// защитой данных. Терять на витрине нечего: она не пишет карточек.
//
// ПОЧЕМУ EmitUnpopulated ОСТАЁТСЯ true. Это дефолт того же маршалера, и на нём стоит контракт
// admin-клиента: незаполненное вложенное сообщение приходит ЯВНЫМ null, и zod-схемы клиента
// разбирают именно эту форму. Меняется РОВНО ОДИН бит — DiscardUnknown; остальные опции
// воспроизводят дефолт v2.21.0 дословно.
//
// ГРАНИЦА СОВМЕСТИМОСТИ (инвентарь переснят 2026-10-26). Бандл admin-клиента СТАРШЕ последнего
// снятия члена enum / поля теперь получает 400 вместо тихой порчи — это принятое поведение, а не
// регрессия. Инвентарь по proto/admin/admin/admin.proto + proto/common/common/*.proto: 15
// зарезервированных ИМЁН членов enum (TECH_CARD_PRESS_ACTION_OPEN, TECH_CARD_TOPSTITCH_MODE_WIDTH,
// TECH_CARD_REINFORCEMENT_FUSIBLE_PATCH, TECH_CARD_REINFORCEMENT_FABRIC_STAY,
// TECH_CARD_MACHINE_TYPE_HARDWARE_ATTACH, TECH_CARD_PEEL_MODE_NONE, TECH_CARD_HOLE_PREP_PRONG_PIERCE,
// TECH_CARD_THREAD_TENSION_OTHER, TECH_CARD_PRESS_TOWARD_SIDE, TECH_CARD_PIECE_FUSING_MODE_SEAM_ALLOWANCE,
// TECH_CARD_INSPECT_COVERAGE_FIRST_OUTPUT, TECH_CARD_CLEANING_KIND_CHALK_REMOVAL,
// TECH_CARD_CLEANING_KIND_ADHESIVE_REMOVAL, TECH_CARD_ZIPPER_APPLICATION_SEPARATING_CF,
// TECH_CARD_ZIPPER_APPLICATION_IN_SEAM_POCKET) и 117 пар (сообщение, зарезервированное ИМЯ поля).
//
// ЧЕТЫРЕ ПАРЫ ИЗ 116 ДОБАВИЛА ВОЛНА ЛЕНТЫ ДИЗАЙНА (уже в master): GetDesignBandResponse —
// version_numbers, latest_version, journal (минты и версии листа сняты подсистемой целиком,
// admin.proto:11874) и DesignBudget — cap (потолок генерации снят как понятие, design.proto:1368).
// Ни одна из четырёх не может дать 400 НИ С КАКИМ бандлом, и это сильнее grep'а: строгость живёт
// на разборе ЗАПРОСА, а обе несущие — только ОТВЕТЫ (GetDesignBandResponse не вход ни одной rpc;
// DesignBudget стоит ровно в GetDesignBandResponse, StartDesignRunResponse, DraftDesignIdeaResponse
// и никуда больше не вложен). Проверка по клиенту проведена всё равно, потому что «поле только в
// ответе» — свойство сегодняшнего proto, а не вечная гарантия: ни feat/design-band-ui 4019d0a1, ни
// origin/beta не объявляют этих ключей в сгенерированных типах и не пишут их руками, а ПРОД-бандл
// admin.grbpwr.com /assets/index-BgsnzCbh.js (1 461 395 Б, sha256 06faf4c5…) содержит 0 ключей и
// 0 строк-литералов на все четыре имени в обоих написаниях. Поимённая раскладка этой пересъёмки —
// у retiredFieldNamePairs в marshaler_test.go.
//
// ПЯТАЯ НОВАЯ ПАРА — SuggestAssemblySkeletonRequest.media_ids (811b791). Это вход и старый клиент
// с ним получает 400 намеренно: глобальный media id позволял передать внешней модели картинку другой
// карточки, поэтому дверь стала text-only и не должна молча принимать снятое поле.
//
// Клиент ветки feat/operation-kinds-ui не эмитит НИ ОДНОГО из ОСТАЛЬНЫХ: сгенерированные типы
// src/api/proto-http/{admin,common}/index.ts не содержат ни одного зарезервированного ключа в
// соответствующем сообщении, снятые члены встречаются ровно трижды — двумя комментариями в
// генерённых файлах, картой ЧТЕНИЯ RETIRED_REINFORCEMENT (operation-options.ts:867-870, на провод
// из формы уходит уже канонизованный PATCH) и фикстурой печатного стенда print-smoke.tsx, который
// ничего не сохраняет. Перед прод-деплоем бека это надо ПЕРЕПРОВЕРИТЬ на прод-бандле клиента
// (он может быть старше беты) — см. Ф8-п.6 плана PHASE-STOP-LOSS. ВАЖНО: списки reserved — не вся
// граница. Поля и члены, снятые с одним лишь reserved-НОМЕРОМ (без имени), получают тот же 400, но
// в инвентарь и растяжку не попадают — их поимённый список у retiredFieldNamePairs в
// marshaler_test.go («СЛЕПОЕ ПЯТНО РАСТЯЖКИ»); прод-проверку вести по объединению обоих списков.
func newAdminJSONMarshaler() *runtime.HTTPBodyMarshaler {
	return &runtime.HTTPBodyMarshaler{
		Marshaler: &runtime.JSONPb{
			MarshalOptions: protojson.MarshalOptions{
				EmitUnpopulated: true, // дефолт v2.21.0; контракт явного null у admin-клиента
			},
			UnmarshalOptions: protojson.UnmarshalOptions{
				DiscardUnknown: false, // ЕДИНСТВЕННОЕ отличие от дефолта: незнакомое = 400, не тишина
			},
		},
	}
}

// newAdminServeMux собирает мукс admin-гейтвея. Вынесен из adminJSONGateway, чтобы тест поднимал
// РОВНО ТОТ мукс, который живёт в проде (со всеми его опциями), и удаление WithMarshalerOption
// красило тест, а не проходило мимо него.
func newAdminServeMux() *runtime.ServeMux {
	return runtime.NewServeMux(
		runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
			switch key {
			case "Grpc-Metadata-Authorization":
				return key, true
			case observability.RequestIDHeader:
				return forwardRequestID(key)
			default:
				return runtime.DefaultHeaderMatcher(key)
			}
		}),
		runtime.WithMarshalerOption(runtime.MIMEWildcard, newAdminJSONMarshaler()),
		runtime.WithErrorHandler(redactBodyDecodeError),
	)
}

// voiceGatewayPath is TranscribeVoice's REST path (admin.proto). Its body is a whole recording.
const voiceGatewayPath = "/api/admin/ai/voice"

// setAiProviderKeyMethod is the gRPC method whose body is a provider key (write-only, admin.proto).
const setAiProviderKeyMethod = "/admin.AdminService/SetAiProviderKey"

// errKeyBodyUnreadable is the one text a provider key body that does not decode answers with.
const errKeyBodyUnreadable = "key could not be read"

// redactBodyDecodeError keeps a secret body out of the error answer. The gateway decodes a body
// before the call ever reaches the server (and its guard), and on a failure answers with the
// decoder's own text, which quotes the offending token: for TranscribeVoice that token is the audio,
// for SetAiProviderKey (a JSON string sent in place of the object, say) it is the key itself.
//   - TranscribeVoice, by its path: the gateway's own decode failure (text "proto:…") is replaced.
//   - SetAiProviderKey, by the method the gateway resolved (runtime.RPCMethod, so no spelling of
//     the path gets past it) and whoever calls it (a console token, a team's super before AI was
//     console-only): every InvalidArgument without the server's field detail is the gateway's own
//     (a body or path decode) and is replaced. The server's refusals carry a field detail and pass
//     as they are (none quotes the value); a field-less one, should a store check ever raise it,
//     gets the constant too: a 400 that says less, never one that says the key.
//
// Every other error goes to the default handler unchanged.
func redactBodyDecodeError(ctx context.Context, mux *runtime.ServeMux, m runtime.Marshaler, w http.ResponseWriter, r *http.Request, err error) {
	if st, ok := status.FromError(err); ok && st.Code() == codes.InvalidArgument {
		switch {
		case r != nil && r.URL != nil && r.URL.Path == voiceGatewayPath && strings.HasPrefix(st.Message(), "proto:"):
			err = status.Error(codes.InvalidArgument, "recording could not be read")
		case isSetAiProviderKey(ctx) && len(st.Details()) == 0:
			err = status.Error(codes.InvalidArgument, errKeyBodyUnreadable)
		}
	}
	runtime.DefaultHTTPErrorHandler(ctx, mux, m, w, r, err)
}

func isSetAiProviderKey(ctx context.Context) bool {
	method, ok := runtime.RPCMethod(ctx)
	return ok && method == setAiProviderKeyMethod
}

// forwardRequestID hands the HTTP request id to the gRPC call as metadata, so a panic or error
// logged on the gRPC side carries the same id. Only with Sentry on; otherwise the default matcher
// decides, exactly as before.
func forwardRequestID(key string) (string, bool) {
	if observability.Enabled() {
		return observability.RequestIDMetadataKey, true
	}
	return runtime.DefaultHeaderMatcher(key)
}

// adminGatewayServiceConfig lifts the gateway's own receive cap for the methods that return file
// bytes. The gateway is a gRPC client of this server, and a client receives 4 MiB by default whatever
// grpcMaxSendMsgSize says, so a sheet between 4 and 10 MiB answered 429 on the way back to the panel.
// It is per method on purpose: every other admin route keeps the limit it had.
var adminGatewayServiceConfig = fmt.Sprintf(
	`{"methodConfig":[{"name":[{"service":%[1]q,"method":"GetTaskFileContent"},{"service":%[1]q,"method":"GetLibraryFileContent"}],"maxResponseMessageBytes":%[2]d}]}`,
	pb_admin.AdminService_ServiceDesc.ServiceName, grpcMaxSendMsgSize)

func (s *Server) adminJSONGateway(ctx context.Context) (http.Handler, error) {
	grpcDialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(adminGatewayServiceConfig),
	}

	apiEndpoint := fmt.Sprintf("%s:%s", s.c.Address, s.c.Port)

	mux := newAdminServeMux()

	err := pb_admin.RegisterAdminServiceHandlerFromEndpoint(ctx, mux, apiEndpoint, grpcDialOpts)
	if err != nil {
		return nil, err
	}
	return mux, nil
}

// platformJSONGateway is the REST face of PlatformService (/api/platform/…), teams mode only.
// Same header matcher as admin: the console token and the Origin reach the interceptor.
func (s *Server) platformJSONGateway(ctx context.Context) (http.Handler, error) {
	grpcDialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	mux := newAdminServeMux()
	if err := pb_admin.RegisterPlatformServiceHandlerFromEndpoint(ctx, mux, fmt.Sprintf("%s:%s", s.c.Address, s.c.Port), grpcDialOpts); err != nil {
		return nil, err
	}
	return mux, nil
}

func (s *Server) frontendJSONGateway(ctx context.Context) (http.Handler, error) {
	grpcDialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}

	apiEndpoint := fmt.Sprintf("%s:%s", s.c.Address, s.c.Port)

	mux := runtime.NewServeMux(
		runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
			switch key {
			case "Grpc-Metadata-Authorization":
				return key, true
			case observability.RequestIDHeader:
				return forwardRequestID(key)
			case tenantbind.ShopHostHeader:
				// The shop the call is for (X18); Grpc-Metadata-X-Shop-Host arrives as the same key.
				return tenantbind.ShopHostMD, true
			default:
				return runtime.DefaultHeaderMatcher(key)
			}
		}),
	)
	err := pb_frontend.RegisterFrontendServiceHandlerFromEndpoint(ctx, mux, apiEndpoint, grpcDialOpts)
	if err != nil {
		return nil, err
	}
	return mux, nil
}

func (s *Server) authJSONGateway(ctx context.Context) (http.Handler, error) {
	grpcDialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}

	apiEndpoint := fmt.Sprintf("%s:%s", s.c.Address, s.c.Port)

	mux := runtime.NewServeMux(
		runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
			switch key {
			case "Grpc-Metadata-Authorization":
				return key, true
			case observability.RequestIDHeader:
				return forwardRequestID(key)
			default:
				return runtime.DefaultHeaderMatcher(key)
			}
		}),
	)

	err := pb_auth.RegisterAuthServiceHandlerFromEndpoint(ctx, mux, apiEndpoint, grpcDialOpts)
	if err != nil {
		return nil, err
	}

	return mux, nil
}

// statuszResponse is the JSON shape of GET /statusz. It carries no secrets —
// only operational counters and timestamps.
type statuszResponse struct {
	Now     string          `json:"now"`
	Commit  string          `json:"commit,omitempty"`
	DB      *statuszDB      `json:"db,omitempty"`
	Workers []statuszWorker `json:"workers"`
	// Stale lists the names of workers whose last success is older than
	// staleThreshold (or that have never run); a convenience summary.
	Stale    []string         `json:"stale,omitempty"`
	Breakers []statuszBreaker `json:"breakers,omitempty"`
	// Problems are boot-time configuration faults that left a feature off (health.Registry.Problems).
	Problems []string       `json:"problems,omitempty"`
	Runtime  statuszRuntime `json:"runtime"`
}

type statuszDB struct {
	OpenConnections    int    `json:"open_connections"`
	InUse              int    `json:"in_use"`
	Idle               int    `json:"idle"`
	WaitCount          int64  `json:"wait_count"`
	WaitDuration       string `json:"wait_duration"`
	MaxOpenConnections int    `json:"max_open_connections"`
}

type statuszWorker struct {
	Name string `json:"name"`
	// LastSuccess is RFC3339, or "never" if the worker has not had a successful
	// tick yet.
	LastSuccess string `json:"last_success"`
	// SecondsSinceLastSuccess is null when the worker has never succeeded, so a
	// never-run worker is not reported as infinitely stale.
	SecondsSinceLastSuccess *int64 `json:"seconds_since_last_success"`
}

type statuszBreaker struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type statuszRuntime struct {
	NumGoroutine int    `json:"num_goroutine"`
	NumCPU       int    `json:"num_cpu"`
	HeapAllocMiB uint64 `json:"heap_alloc_mib"`
	SysMiB       uint64 `json:"sys_mib"`
	NumGC        uint32 `json:"num_gc"`
}

// statuszStaleThreshold is the age past which a worker's last success is flagged
// in the Stale summary. It is generous so a worker with a long interval (e.g.
// ga4sync / tier management run hourly+) is not flagged between normal ticks.
const statuszStaleThreshold = 6 * time.Hour

// handleStatusz renders the operational status JSON. It is registered behind
// admin auth, so it is never world-readable.
func (s *Server) handleStatusz(w http.ResponseWriter, r *http.Request) {
	reg := s.healthRegistry
	now := time.Now()

	resp := statuszResponse{
		Now:     now.UTC().Format(time.RFC3339),
		Commit:  s.c.CommitHash,
		Workers: make([]statuszWorker, 0, len(reg.Workers)),
	}

	if reg.DB != nil {
		st := reg.DB.Stats()
		resp.DB = &statuszDB{
			OpenConnections:    st.OpenConnections,
			InUse:              st.InUse,
			Idle:               st.Idle,
			WaitCount:          st.WaitCount,
			WaitDuration:       st.WaitDuration.String(),
			MaxOpenConnections: st.MaxOpenConnections,
		}
	}

	for _, wk := range reg.Workers {
		ws := statuszWorker{Name: wk.Name()}
		last := wk.LastSuccess()
		if last.IsZero() {
			ws.LastSuccess = "never"
			resp.Stale = append(resp.Stale, wk.Name())
		} else {
			ws.LastSuccess = last.UTC().Format(time.RFC3339)
			secs := int64(now.Sub(last).Seconds())
			ws.SecondsSinceLastSuccess = &secs
			if now.Sub(last) > statuszStaleThreshold {
				resp.Stale = append(resp.Stale, wk.Name())
			}
		}
		resp.Workers = append(resp.Workers, ws)
	}

	resp.Problems = append(resp.Problems, reg.Problems...)

	for _, b := range reg.Breakers {
		if b.StateFunc == nil {
			continue
		}
		resp.Breakers = append(resp.Breakers, statuszBreaker{
			Name:  b.BreakerName,
			State: b.StateFunc().String(),
		})
	}

	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)
	const miB = 1024 * 1024
	resp.Runtime = statuszRuntime{
		NumGoroutine: goruntime.NumGoroutine(),
		NumCPU:       goruntime.NumCPU(),
		HeapAllocMiB: ms.HeapAlloc / miB,
		SysMiB:       ms.Sys / miB,
		NumGC:        ms.NumGC,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Default().ErrorContext(r.Context(), "failed to encode statusz response",
			slog.String("err", err.Error()),
		)
	}
}

func authGRPCPath(path string) bool {
	return strings.HasPrefix(path, "/auth.AuthService/")
}

// Start starts the server
func (s *Server) Start(ctx context.Context,
	adminServer *admin.Server,
	frontendServer *frontend.Server,
	authServer *auth.Server,
) error {
	// Refuse boot on a bad HTTP_ALLOWED_ORIGIN_REGEX before anything listens.
	if _, err := compileOriginRegex(s.c.AllowedOriginRegex); err != nil {
		return err
	}
	// The tenant binder learns the control plane from the auth server (teams mode), and the
	// admin chain gets the binder. Teams mode off the binder stays static (team #1 only).
	if b, ok := s.tenantBinder.(*tenantbind.Binder); ok {
		// An allowed origin (dev, the console, CORS-only pages) names no shop (X18).
		b.SetAllowedOrigins(s.c.AllowedOrigins)
		if st, cfg, on := authServer.PlatformStore(); on {
			b.UsePlatform(st, cfg)
			// A member removed or re-roled is refused on the next call, not after the cache TTL.
			adminServer.SetSessionInvalidator(b.InvalidateSession)
			// A team #1 member's legacy tokens (no session) die with the same change.
			adminServer.SetCredentialsInvalidator(b.InvalidateCredentials)
		}
		authServer.SetEdge(b)
	}

	opts := []grpcSlog.Option{
		grpcSlog.WithLogOnEvents(grpcSlog.StartCall, grpcSlog.FinishCall),
		// Add any other option (check functions starting with logging.With).
	}

	// Recovery must be the outermost interceptor so it catches panics from the
	// logging/auth interceptors and the handlers alike; grpc-go runs each call in
	// its own goroutine with no recover, so an unhandled panic kills the process.
	recoveryOpts := []grpcRecovery.Option{
		grpcRecovery.WithRecoveryHandlerContext(middleware.GRPCPanicHandler),
	}

	newGRPCServer := func(maxRecv, maxSend int, unknown bool) *grpc.Server {
		serverOptions := []grpc.ServerOption{
			grpc.MaxRecvMsgSize(maxRecv),
			grpc.MaxSendMsgSize(maxSend),
			// Bound per-connection stream fan-out.
			grpc.MaxConcurrentStreams(grpcMaxConcurrentStreams),
			// Reap idle/half-open HTTP/2 connections. MaxConnectionAge is deliberately
			// unset so the loopback gateway client and long-lived frontend streams are
			// never periodically force-closed; see the const block for rationale.
			grpc.KeepaliveParams(keepalive.ServerParameters{
				MaxConnectionIdle: grpcKeepaliveMaxConnectionIdle,
				Time:              grpcKeepaliveTime,
				Timeout:           grpcKeepaliveTimeout,
			}),
			// PermitWithoutStream keeps the (mostly stream-less) loopback gateway
			// connection alive; MinTime stays modest so compliant clients aren't dropped.
			grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime:             grpcKeepaliveMinTime,
				PermitWithoutStream: true,
			}),
			grpc.ChainUnaryInterceptor(
				// Outside recovery: the per-call Sentry hub must be in the context the recovery
				// handler gets. A pass-through when SENTRY_DSN is unset.
				observability.UnaryServerInterceptor(),
				grpcRecovery.UnaryServerInterceptor(recoveryOpts...),
				// Team of the call, before auth (auth reads the team's admins).
				s.tenantUnary(),
				// Right after the team binder: the call's Sentry hub carries the team (panics too).
				observability.TeamUnaryInterceptor(),
				grpcSlog.UnaryServerInterceptor(log.InterceptorLogger(slog.Default()), opts...),
				authServer.UnaryAdminAuthInterceptor(),
				// After auth (the team of an admin call is bound): one team's share of the pool, of
				// heavy work and of AI calls (X15); a pass-through when unset.
				s.teamFairUnary(),
				// After auth (the caller is resolved): GetTechCard and tech-card writes stamp the
				// caller's «recent techcards» row, best-effort, once the handler has succeeded.
				adminServer.RecentTechCardsUnary(),
				// After auth (the team's DB is bound): the read-only colourway display name + main hex
				// on production / packing / storefront messages that carry only the id or SKU.
				adminServer.ColorwayFacesUnary(),
				// Private team files (X13): signed urls out, the signature cut off what comes back in.
				s.fileURLUnary(),
				// Innermost: an upload over the team's storage cap is one code, not a 500.
				storageFullUnary(),
				// Innermost too: a call refused by the team's monthly AI cap is one code (lane 3).
				aiCapUnary(),
			),
			grpc.ChainStreamInterceptor(
				observability.StreamServerInterceptor(),
				grpcRecovery.StreamServerInterceptor(recoveryOpts...),
				s.noShopStreamInterceptor(),
				s.tenantStream(),
				observability.TeamStreamInterceptor(),
				grpcSlog.StreamServerInterceptor(log.InterceptorLogger(slog.Default()), opts...),
				authServer.StreamAdminAuthInterceptor(),
			),
		}
		if unknown {
			serverOptions = append(serverOptions, s.unknownServiceOption())
		}
		return grpc.NewServer(serverOptions...)
	}
	s.gs = newGRPCServer(grpcMaxRecvMsgSize, grpcMaxSendMsgSize, true)
	s.authGS = newGRPCServer(grpcAuthMaxRecvMsgSize, grpcAuthMaxSendMsgSize, false)
	pb_admin.RegisterAdminServiceServer(s.gs, adminServer)
	// No storefront API (no shop and no team shops): FrontendService is not registered; its calls
	// answer Unavailable (noshop.go).
	if !s.storefrontOff() {
		pb_frontend.RegisterFrontendServiceServer(s.gs, frontendServer)
	}
	pb_auth.RegisterAuthServiceServer(s.authGS, authServer)
	// PlatformService exists only in teams mode (a control plane is set).
	if st, pcfg, ok := authServer.PlatformStore(); ok {
		ps := platform.New(st)
		ps.SetConfig(pcfg)
		ps.SetBudgetZone(s.budgetZone)
		ps.SetPasswordCheck(authServer.CheckOperatorPassword)
		if b, ok := s.tenantBinder.(*tenantbind.Binder); ok {
			ps.SetInvalidator(b.InvalidateTeam)
			ps.SetSessionInvalidator(b.InvalidateSession)
			ps.SetShopInvalidator(b.InvalidateShop)
		}
		if s.shopInvalidate != nil {
			ps.SetShopInvalidator(s.shopInvalidate)
		}
		pb_admin.RegisterPlatformServiceServer(s.gs, ps)
		s.platformOn = true
	}

	var clientHTTPHandler http.Handler
	handler := middleware.ClientIdentifier(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.Contains(r.Header.Get("Content-Type"), "application/grpc") {
			if authGRPCPath(r.URL.Path) {
				s.authGS.ServeHTTP(w, r)
			} else {
				s.gs.ServeHTTP(w, r)
			}
		} else {
			if clientHTTPHandler == nil {
				w.WriteHeader(http.StatusNotImplemented)
				return
			}
			clientHTTPHandler.ServeHTTP(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(ctx)
	hsDone := make(chan struct{})

	go func() {
		<-hsDone
		close(s.done)
	}()

	listenerAddr := fmt.Sprintf("%s:%s", s.c.Address, s.c.Port)
	s.hs = &http.Server{
		Addr:    listenerAddr,
		Handler: h2c.NewHandler(handler, &http2.Server{}),
		// Slow-loris hardening. ReadHeaderTimeout caps how long a client may take
		// to send request headers; IdleTimeout reaps idle keep-alive connections;
		// MaxHeaderBytes bounds header size.
		// ReadTimeout and WriteTimeout are intentionally omitted: this server
		// multiplexes h2c gRPC (long-lived streams / SSE) and large media uploads
		// to the bucket on the same port. A WriteTimeout would kill long-lived
		// streaming responses, and a ReadTimeout would abort slow but legitimate
		// large upload / streaming request bodies. The per-connection slow-loris
		// risk is instead bounded by ReadHeaderTimeout + IdleTimeout.
		// TODO: make configurable via httpapi.Config.
		ReadHeaderTimeout: serverReadHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaderBytes,
	}

	go func() {
		commitInfo := ""
		if s.c.CommitHash != "" {
			commitInfo = fmt.Sprintf(" commit: %s", s.c.CommitHash)
		}
		slog.Default().InfoContext(ctx, fmt.Sprintf("grbpwr-products-manager new listener on: http://%v%s", listenerAddr, commitInfo))
		err := s.hs.ListenAndServe()
		if err == http.ErrServerClosed {
			slog.Default().InfoContext(ctx, "http server returned")
		} else {
			slog.Default().ErrorContext(ctx, "http server exited with an error",
				slog.String("error", err.Error()),
			)
		}
		cancel()
		close(hsDone)
	}()

	clientHTTPHandler, err := s.setupHTTPAPI(ctx, authServer)
	if err != nil {
		cancel()
		return err
	}

	return nil
}
