package auth

import (
	"context"
	"testing"
	"time"

	authjwt "github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// consoleOnlyMethods are the AI providers panel by name, not from the rbac map: the promise is
// about these six RPCs (accounts-flow lane G — the panel is the console's, never a team's).
var consoleOnlyMethods = []string{
	"/admin.AdminService/GetAiProvidersConfig",
	"/admin.AdminService/UpdateAiProvider",
	"/admin.AdminService/SetAiProviderKey",
	"/admin.AdminService/SetAiDefaults",
	"/admin.AdminService/SetAiRoute",
	"/admin.AdminService/GetAiSpendReport",
}

func wantConsoleOnly(t *testing.T, label string, err error) {
	t.Helper()
	if st, _ := status.FromError(err); st.Code() != codes.PermissionDenied || st.Message() != msgConsoleOnly {
		t.Errorf("%s: %v, want PermissionDenied %s", label, err, msgConsoleOnly)
	}
}

// Teams mode: every team sign-in is refused on every panel method, reads and writes alike —
// team #1's owner with super (its own host and the legacy admin origin), a scoped member with
// settings:write, an operator who entered team #1 or another team, a legacy team #1 super token,
// a root token, and a team whose ai_providers switch is on.
func TestEdgeConsoleOnlyRefusesEveryTeamSignIn(t *testing.T) {
	e := newEdge()
	// Another team with the panel's feature forced on: a team's switch never opens the door.
	acmeAll := feature.Effective(7, tenant.ProfileAll, nil)
	acmeAll[feature.AIProviders] = true
	e.features[7] = acmeAll
	srv := newEdgeServer(t, e)

	opInto := func(tid int64) string {
		tok, err := authjwt.NewTeamTokenAt(srv.JwtAuth, time.Hour, authjwt.TeamClaims{
			Handle: "lekalo", UserID: 42, TeamID: tid, SessionID: "live", Audience: authjwt.AudTeam, Super: true, Operator: true,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	teamOneOwner := teamToken(t, srv, authjwt.TeamClaims{TeamID: 1, Audience: authjwt.AudTeam, Super: true})
	cases := []struct{ name, token, origin string }{
		{"team #1 owner super, its host", teamOneOwner, "https://grbpwr.lekalo.studio"},
		{"team #1 owner super, legacy origin", teamOneOwner, legacyOrigin},
		{"team #1 owner super, no origin", teamOneOwner, ""},
		{"team #1 member settings:write", teamToken(t, srv, authjwt.TeamClaims{TeamID: 1, Audience: authjwt.AudTeam, Perms: []string{"settings:write"}}), "https://grbpwr.lekalo.studio"},
		{"operator entered team #1", opInto(1), "https://grbpwr.lekalo.studio"},
		{"operator entered acme", opInto(7), acmeOrigin},
		{"legacy team #1 super", legacyToken(t, srv), legacyOrigin},
		{"acme owner super, ai_providers on", teamToken(t, srv, authjwt.TeamClaims{TeamID: 7, Audience: authjwt.AudTeam, Super: true}), acmeOrigin},
		{"root token", teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudRoot}), ""},
	}
	for _, m := range consoleOnlyMethods {
		for _, c := range cases {
			ctx, err := callAdmin(srv, m, c.token, c.origin)
			wantConsoleOnly(t, m+" / "+c.name, err)
			if ctx != nil {
				t.Errorf("%s / %s: the handler ran", m, c.name)
			}
		}
	}
}

// Teams mode: an operator signed in to the console reaches every panel method, on team #1, as a
// super with their handle — whatever Host / X-Team / Origin the request carries.
func TestEdgeConsoleOnlyOperatorPasses(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	srv.platform.cfg.OperatorSecondStep = "on"
	op := teamToken(t, srv, authjwt.TeamClaims{Handle: "im", Audience: authjwt.AudConsole, UserID: 42, SecondStep: true})
	for _, m := range consoleOnlyMethods {
		for _, from := range []struct{ origin, host, xteam string }{
			{"https://console.lekalo.studio", "", ""},
			// A request presented as another team still runs on team #1: nothing on this path reads it.
			{acmeOrigin, "acme.lekalo.studio", "acme"},
		} {
			ctx, err := callAdminAs(srv, m, op, from.origin, from.host, from.xteam)
			if err != nil {
				t.Fatalf("%s from %s: operator refused: %v", m, from.origin, err)
			}
			team, ok := tenant.From(ctx)
			if !ok || team.ID != tenant.TeamOneID {
				t.Fatalf("%s: bound team %+v (ok=%v), want team #1", m, team, ok)
			}
			if got := GetAdminUsername(ctx); got != "im" {
				t.Errorf("%s: username %q, want the operator's handle", m, got)
			}
			if az, ok := GetAdminAuthz(ctx); !ok || !az.Super {
				t.Errorf("%s: authz %+v, want super", m, az)
			}
			if c, ok := GetPlatformCaller(ctx); !ok || c.UserID != 42 {
				t.Errorf("%s: platform caller %+v", m, c)
			}
			if w, ok := GetWorkspace(ctx); !ok || !w.Operator || w.Team.ID != tenant.TeamOneID || w.UserID != 42 {
				t.Errorf("%s: workspace %+v", m, w)
			}
		}
	}
}

// Teams mode: a console token that is not good enough is refused like on PlatformService.
func TestEdgeConsoleOnlyConsoleChecks(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	srv.platform.cfg.OperatorSecondStep = "on"
	const m = "/admin.AdminService/SetAiProviderKey"
	for name, tc := range map[string]struct {
		token string
		code  codes.Code
	}{
		"non-operator":   {teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudConsole, UserID: 43, SecondStep: true}), codes.PermissionDenied},
		"no second step": {teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudConsole, UserID: 42}), codes.Unauthenticated},
		"dead session":   {teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudConsole, UserID: 42, SessionID: "gone", SecondStep: true}), codes.Unauthenticated},
		"garbage":        {"not-a-jwt", codes.Unauthenticated},
	} {
		ctx, err := callAdmin(srv, m, tc.token, "")
		if status.Code(err) != tc.code || ctx != nil {
			t.Errorf("%s: %v (handler ran: %v), want %s", name, err, ctx != nil, tc.code)
		}
	}
	// No token at all.
	if _, err := srv.UnaryAdminAuthInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: m},
		func(context.Context, any) (any, error) { return nil, nil }); status.Code(err) != codes.Unauthenticated {
		t.Errorf("no token: %v, want Unauthenticated", err)
	}
}

// A console token still opens no other AdminService method: the console door is these six only.
func TestEdgeConsoleTokenOpensNoTeamMethod(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	op := teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudConsole, UserID: 42})
	for _, m := range adminMethods() {
		if rbac.ConsoleOnly(m) {
			continue
		}
		if ctx, err := callAdmin(srv, m, op, ""); err == nil || ctx != nil {
			t.Errorf("%s: a console token passed the team chain", m)
		}
	}
}

// The team chain refuses a console-only method on its own too (guard is the first lock, this the
// second): no other way into adminChain runs the panel with a team token.
func TestEdgeAdminChainRefusesConsoleOnly(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	tok := teamToken(t, srv, authjwt.TeamClaims{TeamID: 1, Audience: authjwt.AudTeam, Super: true})
	for _, m := range consoleOnlyMethods {
		_, err := srv.adminChain(context.Background(), adminCall{
			token: tok, method: m, grpcMethod: m,
			features: func() ([]feature.Key, bool) { return feature.ForMethod(m) },
		})
		wantConsoleOnly(t, m, err)
	}
}

// Every method rbac marks ConsoleOnly is in the list above and in the AdminService: the edge's door
// and the test's promise are the same six.
func TestEdgeConsoleOnlySetIsThePanel(t *testing.T) {
	inService := map[string]bool{}
	for _, m := range adminMethods() {
		inService[m] = true
	}
	want := map[string]bool{}
	for _, m := range consoleOnlyMethods {
		want[m] = true
		if !inService[m] {
			t.Errorf("%s is not an AdminService method", m)
		}
	}
	for _, m := range adminMethods() {
		if rbac.ConsoleOnly(m) != want[m] {
			t.Errorf("rbac.ConsoleOnly(%s) = %v", m, rbac.ConsoleOnly(m))
		}
	}
	if len(pb_admin.AdminService_ServiceDesc.Methods) < 100 {
		t.Fatal("the descriptor walk must cover the whole AdminService")
	}
}

// Teams mode off (one store, no console): the installation's super keeps the panel, as before.
func TestEdgeConsoleOnlyModeOffStaysSuper(t *testing.T) {
	srv := newEdgeServer(t, nil)
	for _, m := range consoleOnlyMethods {
		if _, err := callAdmin(srv, m, legacyToken(t, srv), ""); err != nil {
			t.Errorf("%s: super refused with teams mode off: %v", m, err)
		}
	}
}
