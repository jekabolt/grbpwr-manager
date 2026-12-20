// Package tenantbind puts the team of a request into its context at the edge, and answers the
// team-plane questions the admin chain asks (directory, features, sessions, operators, origins).
//
// Every gRPC method and every chi route has exactly one binding class (Class). The binder binds
// the classes it can resolve by itself — storefront, token (team #1), legacy auth (team #1) — and
// leaves the claim class to the admin chain in internal/apisrv/auth, which knows the token.
//
// Teams mode OFF (no control plane) behaves exactly like the single-tenant binary: every call,
// stream and request that is not bound by a token runs as team #1.
package tenantbind

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"golang.org/x/sync/singleflight"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/ttlsweep"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// cacheTTL bounds low-risk control-plane caches. Authentication state uses sessionCacheTTL below.
const cacheTTL = 15 * time.Second

// sessionCacheTTL bounds stale positive session, membership and legacy-token generation answers
// across instances. Same-instance revocations also invalidate these caches immediately.
const sessionCacheTTL = time.Second

// sessionCacheMax bounds the session cache; expired entries are swept when it is reached.
const sessionCacheMax = 20000

// sweepLocked drops the expired entries of every cache of the binder when a sweep is due (once a
// minute, or at once when the per-team / per-user caches reach shopCacheMax). Caller holds cacheMu.
func (b *Binder) sweepLocked(now time.Time) {
	size := max(len(b.features), len(b.operators), len(b.shopStates))
	if !b.sweep.Due(now, size, shopCacheMax) {
		return
	}
	gone := func(t time.Time) bool { return !now.Before(t) }
	b.features = ttlsweep.Sweep(b.features, func(e featureEntry) bool { return gone(e.expires) }, shopCacheMax)
	b.operators = ttlsweep.Sweep(b.operators, func(e boolEntry) bool { return gone(e.expires) }, shopCacheMax)
	b.shopStates = ttlsweep.Sweep(b.shopStates, func(e shopStateEntry) bool { return gone(e.expires) }, shopCacheMax)
	b.shopHosts = ttlsweep.Sweep(b.shopHosts, func(e shopHostEntry) bool { return gone(e.expires) }, shopCacheMax)
	b.sessions = ttlsweep.Sweep(b.sessions, func(e boolEntry) bool { return gone(e.expires) }, sessionCacheMax)
	b.members = ttlsweep.Sweep(b.members, func(e memberEntry) bool { return gone(e.expires) }, sessionCacheMax)
	b.credGens = ttlsweep.Sweep(b.credGens, func(e credGenEntry) bool { return gone(e.expires) }, sessionCacheMax)
}

// controlPlane is what the binder reads from the control plane (platformstore.Store in prod, a
// fake in tests).
type controlPlane interface {
	Directory() tenant.Directory
	TeamByIDUncached(ctx context.Context, teamID int64) (tenant.Team, error)
	SessionActive(ctx context.Context, sid string) (bool, error)
	FeatureOverrides(ctx context.Context, teamID int64) (map[string]bool, error)
	OperatorActive(ctx context.Context, userID int64) (bool, error)
	// TeamSession reads the live tuple behind a team token: the session sid of user uid in team
	// tid (aud team) is not revoked, the platform user is active and the membership is active.
	// ok=false when any part is missing; role is the membership role.
	TeamSession(ctx context.Context, sid string, uid, tid int64) (role string, ok bool, err error)
	// LegacyCredGen is the credential generation of the team #1 admin with this handle (the
	// platform user linked through team #1 membership; 0 when none): a legacy team #1 token is
	// valid only while it carries exactly this value.
	LegacyCredGen(ctx context.Context, handle string) (int64, error)
}

// Membership is the live state behind a team token (TeamSession).
type Membership struct {
	UserID int64
	TeamID int64
	Role   string // "owner" or "member"
	Active bool
}

type memberEntry struct {
	m       Membership
	expires time.Time
}

// MsgTeamMismatch is the error text when the Host / X-Team of a request name no team that can serve
// it (an invalid or unknown address, Host and X-Team disagree) or not the token's team.
const MsgTeamMismatch = "team_mismatch"

// teamMismatchStatus is the refusal RequestedTeam returns for such a request (a func, not a package var: G4).
func teamMismatchStatus() error { return status.Error(codes.PermissionDenied, MsgTeamMismatch) }

type featureEntry struct {
	eff     map[feature.Key]bool
	expires time.Time
}

type boolEntry struct {
	ok      bool
	expires time.Time
}

type credGenEntry struct {
	gen     int64
	expires time.Time
}

// Binder is the edge binder.
type Binder struct {
	teamOne tenant.Team
	now     func() time.Time

	mu            sync.RWMutex
	plane         controlPlane // nil = teams mode off
	dir           tenant.Directory
	storefrontID  int64
	baseDomain    string
	legacyOrigins map[string]bool
	behind        func(tenant.Team) bool // nil = every team is current
	tokenTeams    TokenTeams             // nil = every public link is team #1 (token.go)
	// shops: the shop lookups (shop.go); nil = teams mode off, every storefront call is the
	// storefront team. storefrontHosts: the storefront team's own shop hosts (TENANT_STOREFRONT_HOSTS),
	// they name the storefront team. corsHosts: hosts of HTTP_ALLOWED_ORIGINS, they name no shop.
	shops           shopPlane
	storefrontHosts map[string]bool
	corsHosts       map[string]bool

	cacheMu   sync.Mutex
	features  map[int64]featureEntry
	sessions  map[string]boolEntry
	operators map[int64]boolEntry
	members   map[string]memberEntry
	// credGens caches LegacyCredGen by lower-cased handle; credEpoch counts invalidations, so a
	// lookup that raced one never stores the answer it read before the change.
	credGens  map[string]credGenEntry
	credEpoch uint64
	// shopHosts / shopStates cache the shop lookups (shop.go; cacheTTL, InvalidateShop drops them).
	shopHosts  map[string]shopHostEntry
	shopStates map[int64]shopStateEntry
	// sweep: every cache above drops its expired entries at most once a minute (sweepLocked), so a
	// key that is never asked for again (a deleted team, a user who left) does not stay for good.
	sweep ttlsweep.Clock
	// shopFlight folds concurrent control-plane lookups of one host into one query (a burst of
	// requests for an uncached host, or a flood of made-up hosts, costs one query each at most).
	shopFlight singleflight.Group
}

// New returns the binder for team #1 with teams mode off. UsePlatform switches teams mode on.
func New(teamOne tenant.Team) (*Binder, error) {
	if teamOne.ID != tenant.TeamOneID || teamOne.DBName == "" {
		return nil, fmt.Errorf("tenantbind: binder needs team #1 with its database, got team %d", teamOne.ID)
	}
	dir, err := tenant.NewStaticDirectory(teamOne)
	if err != nil {
		return nil, fmt.Errorf("tenantbind: %w", err)
	}
	return &Binder{
		teamOne:      teamOne,
		now:          time.Now,
		dir:          dir,
		storefrontID: tenant.TeamOneID,
		features:     map[int64]featureEntry{},
		sessions:     map[string]boolEntry{},
		operators:    map[int64]boolEntry{},
		members:      map[string]memberEntry{},
		credGens:     map[string]credGenEntry{},
	}, nil
}

// NewCompat is the wave-1 name of New, kept so app.go keeps compiling until it is renamed.
//
// Deprecated: use New.
func NewCompat(teamOne tenant.Team) (*Binder, error) { return New(teamOne) }

// UsePlatform switches teams mode on: the directory, sessions, feature overrides and operators come
// from the control plane. A nil store keeps teams mode off.
func (b *Binder) UsePlatform(st *platformstore.Store, cfg platformstore.Config) {
	if st == nil {
		return
	}
	b.usePlane(storePlane{st}, cfg)
}

func (b *Binder) usePlane(p controlPlane, cfg platformstore.Config) {
	legacy := map[string]bool{}
	for _, o := range cfg.LegacyOrigins() {
		if n := normOrigin(o); n != "" {
			legacy[n] = true
		}
	}
	sf := cfg.StorefrontTeamID
	switch {
	case cfg.NoShop():
		sf = 0 // no storefront team: only team shops, each by its own host
	case sf <= 0:
		sf = tenant.TeamOneID
	}
	b.mu.Lock()
	b.plane = p
	b.dir = p.Directory()
	b.storefrontID = sf
	b.baseDomain = strings.ToLower(strings.Trim(strings.TrimSpace(cfg.BaseDomain), "."))
	b.legacyOrigins = legacy
	b.shops, _ = p.(shopPlane)
	b.mu.Unlock()
	b.InvalidateTeam(0)
	b.InvalidateShop(0)
}

func (b *Binder) state() (controlPlane, tenant.Directory) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.plane, b.dir
}

// TeamsMode reports whether a control plane is wired.
func (b *Binder) TeamsMode() bool {
	p, _ := b.state()
	return p != nil
}

// TeamOne returns team #1 as configured at boot.
func (b *Binder) TeamOne() tenant.Team { return b.teamOne }

// TeamByID resolves a team. Team #1 is always the boot-time team (it can never be suspended and
// its database is fixed at boot), so the legacy admin keeps working through a control-plane blip.
func (b *Binder) TeamByID(ctx context.Context, id int64) (tenant.Team, error) {
	if id == tenant.TeamOneID {
		return b.teamOne, nil
	}
	_, dir := b.state()
	return dir.ByID(ctx, id)
}

// teamBySlug resolves a team by slug (team #1 included).
func (b *Binder) teamBySlug(ctx context.Context, slug string) (tenant.Team, error) {
	if strings.EqualFold(slug, b.teamOne.Slug) {
		return b.teamOne, nil
	}
	_, dir := b.state()
	return dir.BySlug(ctx, strings.ToLower(slug))
}

// ErrNoStorefront: the installation has no storefront team (TENANT_STOREFRONT_TEAM_ID=none).
var ErrNoStorefront = errors.New("tenantbind: no storefront team on this installation")

// StorefrontTeam is the team the public storefront and the webhooks run as. ErrNoStorefront when
// there is none (TENANT_STOREFRONT_TEAM_ID=none): only team shops run, each by its own host.
func (b *Binder) StorefrontTeam(ctx context.Context) (tenant.Team, error) {
	b.mu.RLock()
	id := b.storefrontID
	b.mu.RUnlock()
	if id <= 0 {
		return tenant.Team{}, ErrNoStorefront
	}
	return b.TeamByID(ctx, id)
}

// UseSchemaCheck injects the predicate «this team's database is behind the binary's migrations»
// (the fleet migrator's). nil restores the default: every team is current.
func (b *Binder) UseSchemaCheck(behind func(tenant.Team) bool) {
	b.mu.Lock()
	b.behind = behind
	b.mu.Unlock()
}

// SchemaBehind reports whether a team's database is behind the binary's migrations: its calls
// answer UNAVAILABLE until the fleet migrator catches it up. Team #1 migrates synchronously at
// boot and is never behind.
func (b *Binder) SchemaBehind(t tenant.Team) bool {
	if t.ID == tenant.TeamOneID {
		return false
	}
	b.mu.RLock()
	behind := b.behind
	b.mu.RUnlock()
	return behind != nil && behind(t)
}

// RequestedTeam is the team a request names by its Host and X-Team header (teams §6). ok=false: it
// names none (teams mode off; the API, root or any non-team host; no header). Host and X-Team
// must agree when both name a team. Host is lower-cased and loses its port and trailing dot; a team
// label is one ASCII slug label under the base domain. An invalid or unknown address and a
// disagreement is refused with PermissionDenied team_mismatch; a control-plane failure is
// Unavailable. The Origin is not consulted: it is a browser defence only.
func (b *Binder) RequestedTeam(ctx context.Context, host, xteam string) (tenant.Team, bool, error) {
	if !b.TeamsMode() {
		return tenant.Team{}, false, nil
	}
	b.mu.RLock()
	base := b.baseDomain
	b.mu.RUnlock()

	fromHost, err := b.hostSlug(host, base)
	if err != nil {
		return tenant.Team{}, false, err
	}
	fromHeader := ""
	if h := strings.ToLower(strings.TrimSpace(xteam)); h != "" {
		if !b.validTeamLabel(h) {
			return tenant.Team{}, false, teamMismatchStatus()
		}
		fromHeader = h
	}
	slug := fromHost
	switch {
	case fromHost != "" && fromHeader != "" && fromHost != fromHeader:
		return tenant.Team{}, false, teamMismatchStatus()
	case slug == "":
		slug = fromHeader
	}
	if slug == "" {
		return tenant.Team{}, false, nil
	}
	t, err := b.teamBySlug(ctx, slug)
	if err != nil {
		if errors.Is(err, tenant.ErrNotFound) {
			return tenant.Team{}, false, teamMismatchStatus()
		}
		return tenant.Team{}, false, status.Error(codes.Unavailable, "team lookup unavailable")
	}
	return t, true, nil
}

// hostSlug returns the team label of a Host under base, "" for a host that names no team.
func (b *Binder) hostSlug(host, base string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.TrimSuffix(h, ".")
	if base == "" || h == "" || h == base || !strings.HasSuffix(h, "."+base) {
		return "", nil
	}
	label := strings.TrimSuffix(h, "."+base)
	if !strings.Contains(label, ".") && label != b.teamOne.Slug && platformHostLabel(label) {
		return "", nil // a platform host (api, console, www …)
	}
	if strings.Contains(label, ".") || !b.validTeamLabel(label) {
		return "", teamMismatchStatus()
	}
	return label, nil
}

// validTeamLabel applies only the address grammar. Registration reservations must not make an
// existing workspace unaddressable (team #1's grbpwr is the permanent example).
func (b *Binder) validTeamLabel(l string) bool {
	return tenant.SlugShaped(l)
}

// platformHostLabel is the fixed set of first-party subdomains that are not workspace hosts. It is
// intentionally not tenant.ReservedSlugs: that larger list is registration/routing policy, while
// this list distinguishes infrastructure hosts from legacy workspace subdomains.
func platformHostLabel(label string) bool {
	switch label {
	case "www", "api", "app", "admin", "console", "beta", "staging", "dev", "vpn",
		"mail", "smtp", "imap", "send", "rsend", "bounce", "files", "cdn", "static",
		"assets", "status", "docs", "help", "support", "auth", "login", "signup",
		"register", "billing", "backend", "shop", "grbpwr", "lekalo", "zoho", "resend":
		return true
	default:
		return false
	}
}

// TeamSession re-checks the live tuple behind a team token (short cache by sid; the cached answer
// must match uid and tid). Teams mode off or an empty sid: not active.
func (b *Binder) TeamSession(ctx context.Context, sid string, uid, tid int64) (role string, active bool, err error) {
	m, err := b.teamSession(ctx, sid, uid, tid)
	return m.Role, m.Active, err
}

func (b *Binder) teamSession(ctx context.Context, sid string, uid, tid int64) (Membership, error) {
	p, _ := b.state()
	if p == nil || sid == "" || uid <= 0 || tid <= 0 {
		return Membership{}, nil
	}
	now := b.now()
	b.cacheMu.Lock()
	e, hit := b.members[sid]
	b.cacheMu.Unlock()
	if !hit || !now.Before(e.expires) || e.m.UserID != uid || e.m.TeamID != tid {
		role, ok, err := p.TeamSession(ctx, sid, uid, tid)
		if err != nil {
			return Membership{}, err
		}
		e = memberEntry{m: Membership{UserID: uid, TeamID: tid, Role: role, Active: ok}, expires: now.Add(sessionCacheTTL)}
		b.cacheMu.Lock()
		if len(b.members) >= sessionCacheMax {
			for k, old := range b.members {
				if !now.Before(old.expires) {
					delete(b.members, k)
				}
			}
			if len(b.members) >= sessionCacheMax {
				b.members = map[string]memberEntry{}
			}
		}
		b.members[sid] = e
		b.sweepLocked(now)
		b.cacheMu.Unlock()
	}
	return e.m, nil
}

// InvalidateSession drops the cached session and membership answers of sid on this instance
// (removal, demotion, sign-out). Other instances see the change within sessionCacheTTL.
func (b *Binder) InvalidateSession(sid string) {
	b.cacheMu.Lock()
	delete(b.members, sid)
	delete(b.sessions, sid)
	b.cacheMu.Unlock()
}

// LegacyCredGen is the credential generation a legacy team #1 token of this handle must carry: the
// linked platform user's credential_gen (every password change or full sign-out bumps it; short cache, dropped on
// this instance by InvalidateCredentials). Legacy tokens carry no session id, so this is how a
// password change reaches them. atLeast is the generation the token carries: a cached value below
// it is read again (generations only grow, so the cache can only be behind, and a token minted
// after a change on another instance must not wait out the TTL). 0 = teams mode off;
// platformstore.LegacyGenGone = no live team #1 member behind the handle.
func (b *Binder) LegacyCredGen(ctx context.Context, handle string, atLeast int64) (int64, error) {
	p, _ := b.state()
	key := strings.ToLower(strings.TrimSpace(handle))
	if p == nil || key == "" {
		return 0, nil
	}
	now := b.now()
	b.cacheMu.Lock()
	e, hit := b.credGens[key]
	epoch := b.credEpoch
	b.cacheMu.Unlock()
	if hit && now.Before(e.expires) && e.gen >= atLeast {
		return e.gen, nil
	}
	gen, err := p.LegacyCredGen(ctx, key)
	if err != nil {
		return 0, err
	}
	b.cacheMu.Lock()
	if b.credEpoch == epoch {
		if len(b.credGens) >= sessionCacheMax {
			b.credGens = map[string]credGenEntry{}
		}
		b.credGens[key] = credGenEntry{gen: gen, expires: now.Add(sessionCacheTTL)}
		b.sweepLocked(now)
	}
	b.cacheMu.Unlock()
	return gen, nil
}

// InvalidateCredentials drops the cached LegacyCredGen of a handle on this instance (password
// reset, change or full sign-out). Other instances see the change within sessionCacheTTL.
func (b *Binder) InvalidateCredentials(handle string) {
	b.cacheMu.Lock()
	delete(b.credGens, strings.ToLower(strings.TrimSpace(handle)))
	b.credEpoch++
	b.cacheMu.Unlock()
}

// InvalidateMember drops every cached answer of user uid in team tid on this instance.
func (b *Binder) InvalidateMember(uid, tid int64) {
	b.cacheMu.Lock()
	for k, e := range b.members {
		if e.m.UserID == uid && e.m.TeamID == tid {
			delete(b.members, k)
		}
	}
	b.cacheMu.Unlock()
}

// RedirectOnlyOrigin mirrors the client's legacy redirect bootstrap. Only a
// single workspace label below the platform base is retired. Infrastructure,
// storefronts and installations without a platform keep their existing rules.
func (b *Binder) RedirectOnlyOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	b.mu.RLock()
	base := b.baseDomain
	b.mu.RUnlock()
	if base == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	label, ok := strings.CutSuffix(host, "."+base)
	return ok && (label == b.teamOne.Slug || tenant.ValidSlug(label) == nil)
}

// OriginAllowed is the second lock of the admin chain (teams §6). An empty origin passes (no
// browser). A current team token comes from the base origin and X-Team names the workspace.
// For team #1, the existing
// PLATFORM_LEGACY_ADMIN_ORIGINS remain accepted. legacy marks a pre-teams token: it is team #1 but
// only the legacy origins admit it.
func (b *Binder) OriginAllowed(origin string, t tenant.Team, legacy bool) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	n := normOrigin(origin)
	if n == "" || b.RedirectOnlyOrigin(n) {
		return false
	}
	b.mu.RLock()
	base, legacyOK := b.baseDomain, b.legacyOrigins[n]
	b.mu.RUnlock()
	if t.ID == tenant.TeamOneID && legacyOK {
		return true
	}
	if legacy || base == "" || t.Slug == "" {
		return false
	}
	return n == "https://"+base
}

// RootOriginAllowed is OriginAllowed's rule for the root host (a provider sign-in starts there,
// teams O §1): the origin must be exactly https://<base>. Unlike OriginAllowed an empty origin
// fails, since only a browser form starts that flow.
func (b *Binder) RootOriginAllowed(origin string) bool {
	n := normOrigin(origin)
	if n == "" {
		return false
	}
	b.mu.RLock()
	base := b.baseDomain
	b.mu.RUnlock()
	return base != "" && n == "https://"+base
}

// CanonicalOrigin is the form every origin rule here compares: scheme and host lower-cased, a
// trailing slash dropped; "" when o is not an origin. Anything keyed on an origin the rules
// admitted (a limiter bucket) keys on this form, so case variants share one key.
func CanonicalOrigin(o string) string { return normOrigin(o) }

// CanonicalOrigin is the package's CanonicalOrigin, for callers that hold the binder behind an
// interface (oauthflow.Origins).
func (b *Binder) CanonicalOrigin(o string) string { return normOrigin(o) }

// normOrigin lower-cases scheme and host and drops a trailing slash; "" when it is not an origin.
func normOrigin(o string) string {
	u, err := url.Parse(strings.TrimSpace(o))
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// SessionActive reports whether a platform session is live (short cache). Teams mode off: false.
func (b *Binder) SessionActive(ctx context.Context, sid string) (bool, error) {
	p, _ := b.state()
	if p == nil || sid == "" {
		return false, nil
	}
	now := b.now()
	b.cacheMu.Lock()
	if e, ok := b.sessions[sid]; ok && now.Before(e.expires) {
		b.cacheMu.Unlock()
		return e.ok, nil
	}
	b.cacheMu.Unlock()
	ok, err := p.SessionActive(ctx, sid)
	if err != nil {
		return false, err
	}
	b.cacheMu.Lock()
	if len(b.sessions) >= sessionCacheMax {
		for k, e := range b.sessions {
			if !now.Before(e.expires) {
				delete(b.sessions, k)
			}
		}
		if len(b.sessions) >= sessionCacheMax {
			b.sessions = map[string]boolEntry{}
		}
	}
	b.sessions[sid] = boolEntry{ok: ok, expires: now.Add(sessionCacheTTL)}
	b.sweepLocked(now)
	b.cacheMu.Unlock()
	return ok, nil
}

// Operator re-checks that a platform user is an active operator (15 s cache). Teams mode off: false.
func (b *Binder) Operator(ctx context.Context, userID int64) (bool, error) {
	p, _ := b.state()
	if p == nil || userID <= 0 {
		return false, nil
	}
	now := b.now()
	b.cacheMu.Lock()
	if e, ok := b.operators[userID]; ok && now.Before(e.expires) {
		b.cacheMu.Unlock()
		return e.ok, nil
	}
	b.cacheMu.Unlock()
	ok, err := p.OperatorActive(ctx, userID)
	if err != nil {
		return false, err
	}
	b.cacheMu.Lock()
	b.sweepLocked(now)
	b.operators[userID] = boolEntry{ok: ok, expires: now.Add(cacheTTL)}
	b.cacheMu.Unlock()
	return ok, nil
}

// Features returns the effective feature switches of a team (15 s cache, InvalidateTeam drops it).
// Teams mode off: team #1, profile all, no overrides.
//
// Teams mode on: profile and overrides both come from the control plane — the same inputs the
// console uses (platform teams list), so the two lists are equal by construction. For team #1
// that means the stored team row, not the boot-time team TeamByID returns (its profile is always
// "all": it is fixed at boot for the database binding, never for features). A failed directory
// read is an error, never a fall back to "all".
func (b *Binder) Features(ctx context.Context, t tenant.Team) (map[feature.Key]bool, error) {
	p, dir := b.state()
	if p == nil {
		return feature.Effective(t.ID, profileOf(t), nil), nil
	}
	now := b.now()
	b.cacheMu.Lock()
	if e, ok := b.features[t.ID]; ok && now.Before(e.expires) {
		b.cacheMu.Unlock()
		return e.eff, nil
	}
	b.cacheMu.Unlock()
	profile := profileOf(t)
	if t.ID == tenant.TeamOneID {
		row, err := dir.ByID(ctx, tenant.TeamOneID)
		if err != nil {
			return nil, fmt.Errorf("tenantbind: team #1 profile: %w", err)
		}
		if row.Profile == "" {
			return nil, fmt.Errorf("tenantbind: team #1 row has no profile")
		}
		profile = row.Profile
	}
	overrides, err := p.FeatureOverrides(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	eff := feature.Effective(t.ID, profile, overrides)
	b.cacheMu.Lock()
	b.sweepLocked(now)
	b.features[t.ID] = featureEntry{eff: eff, expires: now.Add(cacheTTL)}
	b.cacheMu.Unlock()
	return eff, nil
}

func profileOf(t tenant.Team) string {
	if t.ID == tenant.TeamOneID && t.Profile == "" {
		return tenant.ProfileAll
	}
	return t.Profile
}

// InvalidateTeam drops this instance's cached features, directory entry and status of a team, so
// a toggle made here is seen by the next call. teamID 0 drops every team's features.
//
// It is a method, not a package function: the binder is the cache owner, and a package-level
// registry would add process-wide mutable state (tenantgate G4a).
func (b *Binder) InvalidateTeam(teamID int64) {
	b.cacheMu.Lock()
	if teamID == 0 {
		b.features = map[int64]featureEntry{}
		b.members = map[string]memberEntry{}
	} else {
		delete(b.features, teamID)
	}
	b.cacheMu.Unlock()
	if teamID != 0 {
		_, dir := b.state()
		dir.Invalidate(teamID)
	}
}

// ---------------------------------------------------------------- binding

// errTeamMismatch: an old (team #1) AuthService call named another team in x-team.
var errTeamMismatch = errors.New("tenantbind: legacy auth is team #1 only")

// bindFor returns the context of a call of the given class, or an error the caller turns into a
// refusal. ClassClaim / ClassPlatform / ClassHealth are left unbound in teams mode (the admin
// chain binds the claim; the control plane and health have no team).
func (b *Binder) bindFor(ctx context.Context, c Class) (context.Context, error) {
	teams := b.TeamsMode()
	switch c {
	case ClassStorefront:
		if b.StorefrontTeamID() <= 0 {
			// No storefront team (TENANT_STOREFRONT_TEAM_ID=none): the only routes of this class that
			// are mounted are the team shops' Stripe webhooks, which bind their team themselves (by the
			// event's account or the address's token). Nothing runs as a guessed team.
			return ctx, nil
		}
		t, err := b.StorefrontTeam(ctx)
		if err != nil {
			return nil, status.Error(codes.Unavailable, "storefront team unavailable")
		}
		if b.SchemaBehind(t) {
			return nil, status.Error(codes.Unavailable, "team is being updated")
		}
		return tenant.With(ctx, t), nil
	case ClassToken:
		// The http edge binds tokens by their own team (Middleware → bindToken); no gRPC method
		// is of this class, so this branch only keeps the old team #1 answer for direct callers.
		return tenant.With(ctx, b.teamOne), nil
	case ClassHealth:
		// Probes, swagger, static files: team #1 in both modes. /readyz pings the strict store, which
		// refuses a ctx with no team (503 on every probe); team #1 is the boot team whose database
		// the process cannot run without, so it is the readiness signal. /livez touches no database.
		return tenant.With(ctx, b.teamOne), nil
	case ClassLegacyAuth:
		if slug := tenant.HeaderSlug(ctx); slug != "" && !strings.EqualFold(slug, b.teamOne.Slug) {
			return nil, status.Error(codes.PermissionDenied, errTeamMismatch.Error())
		}
		return tenant.With(ctx, b.teamOne), nil
	case ClassXTeam, ClassClaim, ClassPlatform:
		if !teams {
			// Exactly as the single-tenant binary: everything runs as team #1.
			return tenant.With(ctx, b.teamOne), nil
		}
		return ctx, nil
	default:
		if !teams {
			return tenant.With(ctx, b.teamOne), nil
		}
		return nil, status.Error(codes.Unimplemented, "unclassified method")
	}
}

// Unary binds the team of a unary call by its method's class. A storefront call is bound to the shop
// it names (shop.go) and refused while that shop is closed (GetShopProfile still answers).
func (b *Binder) Unary() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		class := ClassifyMethod(info.FullMethod)
		if class == ClassStorefront {
			sh, origin := shopMD(ctx)
			bound, err := b.bindStorefront(ctx, sh, origin, info.FullMethod != shopProfileMethod)
			if err != nil {
				return nil, err
			}
			return handler(bound, req)
		}
		bound, err := b.bindFor(ctx, class)
		if err != nil {
			return nil, err
		}
		return handler(bound, req)
	}
}

// Stream binds the team of a stream by its method's class.
func (b *Binder) Stream() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		class := ClassifyMethod(info.FullMethod)
		var bound context.Context
		var err error
		if class == ClassStorefront {
			sh, origin := shopMD(ss.Context())
			bound, err = b.bindStorefront(ss.Context(), sh, origin, true)
		} else {
			bound, err = b.bindFor(ss.Context(), class)
		}
		if err != nil {
			return err
		}
		return handler(srv, &boundStream{ServerStream: ss, ctx: bound})
	}
}

// Middleware binds the team of a chi / net/http request by its path's class.
func (b *Binder) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		class := ClassifyPath(r.URL.Path)
		if class == ClassToken {
			b.serveToken(w, r, next)
			return
		}
		var bound context.Context
		var err error
		if class == ClassStorefront && isFrontendPath(r.URL.Path) {
			// The shop is bound here for the request's own handlers; the gRPC call behind the gateway
			// binds it again and refuses a closed shop (Unary).
			sh, origin := shopHeaders(r)
			bound, err = b.bindStorefront(r.Context(), sh, origin, false)
		} else {
			bound, err = b.bindFor(r.Context(), class)
		}
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			switch status.Code(err) {
			case codes.Unavailable:
				w.WriteHeader(http.StatusServiceUnavailable)
			case codes.NotFound:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"` + status.Convert(err).Message() + `"}`))
				return
			default:
				w.WriteHeader(http.StatusForbidden)
			}
			if m := status.Convert(err).Message(); m == MsgShopMismatch {
				_, _ = w.Write([]byte(`{"error":"` + m + `"}`))
				return
			}
			_, _ = w.Write([]byte(`{"error":"team unavailable"}`))
			return
		}
		next.ServeHTTP(w, r.WithContext(bound))
	})
}

type boundStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *boundStream) Context() context.Context { return s.ctx }

// ---------------------------------------------------------------- control plane over the store

// storePlane is controlPlane over platformstore.Store; the operator re-check reads platform_user.
type storePlane struct{ st *platformstore.Store }

func (p storePlane) Directory() tenant.Directory { return p.st.Directory() }
func (p storePlane) TeamByIDUncached(ctx context.Context, teamID int64) (tenant.Team, error) {
	return p.st.TeamByIDUncached(ctx, teamID)
}
func (p storePlane) SessionActive(ctx context.Context, sid string) (bool, error) {
	ok, err := p.st.SessionActive(ctx, sid)
	if ok && err == nil {
		p.touch(ctx, sid)
	}
	return ok, err
}

// touch moves a session found live on a cache miss to «seen now» (the device list's last seen; the
// store writes at most every platformstore.TouchEvery). A failure costs only that freshness.
func (p storePlane) touch(ctx context.Context, sid string) {
	if err := p.st.TouchSession(ctx, sid, time.Now().UTC().Truncate(time.Millisecond)); err != nil {
		slog.WarnContext(ctx, "tenantbind: touch session", slog.String("err", err.Error()))
	}
}
func (p storePlane) FeatureOverrides(ctx context.Context, teamID int64) (map[string]bool, error) {
	return p.st.FeatureOverrides(ctx, teamID)
}

func (p storePlane) TeamSession(ctx context.Context, sid string, uid, tid int64) (string, bool, error) {
	role, ok, err := p.st.TeamSession(ctx, sid, uid, tid)
	if ok && err == nil {
		p.touch(ctx, sid)
	}
	return role, ok, err
}
func (p storePlane) LegacyCredGen(ctx context.Context, handle string) (int64, error) {
	return p.st.LegacyCredGen(ctx, handle)
}
func (p storePlane) OperatorActive(ctx context.Context, userID int64) (bool, error) {
	var row struct {
		IsOperator bool   `db:"is_operator"`
		Status     string `db:"status"`
	}
	err := p.st.DB().GetContext(ctx, &row, `SELECT is_operator, status FROM platform_user WHERE id = ?`, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("tenantbind: operator: %w", err)
	}
	return row.IsOperator && row.Status == "active", nil
}
