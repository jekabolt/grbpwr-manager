package auth

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	authjwt "github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// panelStub answers the panel's reads and one write, and one team method, counting what reached it.
type panelStub struct {
	pb_admin.UnimplementedAdminServiceServer
	reached atomic.Int32
	orders  atomic.Int32
}

func (p *panelStub) GetAiProvidersConfig(context.Context, *pb_admin.GetAiProvidersConfigRequest) (*pb_admin.GetAiProvidersConfigResponse, error) {
	p.reached.Add(1)
	return &pb_admin.GetAiProvidersConfigResponse{}, nil
}

func (p *panelStub) GetAiSpendReport(context.Context, *pb_admin.GetAiSpendReportRequest) (*pb_admin.GetAiSpendReportResponse, error) {
	p.reached.Add(1)
	return &pb_admin.GetAiSpendReportResponse{}, nil
}

func (p *panelStub) SetAiDefaults(context.Context, *pb_admin.SetAiDefaultsRequest) (*pb_admin.SetAiDefaultsResponse, error) {
	p.reached.Add(1)
	return &pb_admin.SetAiDefaultsResponse{}, nil
}

func (p *panelStub) ListOrders(context.Context, *pb_admin.ListOrdersRequest) (*pb_admin.ListOrdersResponse, error) {
	p.orders.Add(1)
	return &pb_admin.ListOrdersResponse{}, nil
}

// httpStack is the production path of an admin REST call: chi /api → Mount("/admin", WithAuth) →
// grpc-gateway (the production header matcher for the token) → a real gRPC server on loopback with
// UnaryAdminAuthInterceptor → the stub.
func httpStack(t *testing.T, srv *Server) (*httptest.Server, *panelStub) {
	t.Helper()
	stub := &panelStub{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(grpc.UnaryInterceptor(srv.UnaryAdminAuthInterceptor()))
	pb_admin.RegisterAdminServiceServer(gs, stub)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	// The production admin mux's matcher (internal/api/http newAdminServeMux): the token header goes
	// through under its own name, the rest by the default rule.
	mux := runtime.NewServeMux(runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
		if key == "Grpc-Metadata-Authorization" {
			return key, true
		}
		return runtime.DefaultHeaderMatcher(key)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := pb_admin.RegisterAdminServiceHandlerFromEndpoint(ctx, mux, lis.Addr().String(),
		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Route("/api", func(r chi.Router) { r.Mount("/admin", srv.WithAuth(mux)) })
	hs := httptest.NewServer(r)
	t.Cleanup(hs.Close)
	return hs, stub
}

type httpAnswer struct {
	code int
	msg  string
}

func doREST(t *testing.T, hs *httptest.Server, verb, path, body, token, origin string) httpAnswer {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(verb, hs.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set(AuthMetadataKey, "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := hs.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	return httpAnswer{resp.StatusCode, out.Message}
}

var panelREST = []struct{ verb, path, body string }{
	{http.MethodGet, "/api/admin/ai/providers", ""},
	{http.MethodGet, "/api/admin/ai/spend?from_day=2026-12-01&to_day=2026-12-19", ""},
	{http.MethodPut, "/api/admin/ai/defaults", "{}"},
}

// The whole REST path, teams mode: a console operator reaches the panel (200), a team sign-in is
// refused with 403 console_only (not signed out), and a console token opens no other /admin route.
func TestConsolePanelOverHTTP(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	srv.platform.cfg.OperatorSecondStep = "on"
	hs, stub := httpStack(t, srv)
	op := teamToken(t, srv, authjwt.TeamClaims{Handle: "im", Audience: authjwt.AudConsole, UserID: 42, SecondStep: true})
	owner := teamToken(t, srv, authjwt.TeamClaims{TeamID: 1, Audience: authjwt.AudTeam, Super: true})
	const console, teamOneOrigin = "https://console.lekalo.studio", "https://grbpwr.lekalo.studio"

	for _, c := range panelREST {
		if got := doREST(t, hs, c.verb, c.path, c.body, op, console); got.code != http.StatusOK {
			t.Errorf("console operator %s %s: %+v, want 200", c.verb, c.path, got)
		}
		if got := doREST(t, hs, c.verb, c.path, c.body, owner, teamOneOrigin); got.code != http.StatusForbidden || got.msg != msgConsoleOnly {
			t.Errorf("team #1 super owner %s %s: %+v, want 403 %s", c.verb, c.path, got, msgConsoleOnly)
		}
	}
	if n := stub.reached.Load(); n != int32(len(panelREST)) {
		t.Fatalf("panel handlers reached %d times, want %d (the operator's calls only)", n, len(panelREST))
	}

	// Lock: a console token on any other /admin route stops at WithAuth (401), never at a handler.
	if got := doREST(t, hs, http.MethodPost, "/api/admin/orders/list", "{}", op, console); got.code != http.StatusUnauthorized {
		t.Errorf("console token on ListOrders: %+v, want 401", got)
	}
	if got := doREST(t, hs, http.MethodPost, "/api/admin/ai/providers", "{}", op, console); got.code == http.StatusOK {
		t.Errorf("console token on a verb the panel does not have: %+v", got)
	}
	if stub.orders.Load() != 0 {
		t.Fatal("a console token reached a team method")
	}
	// The outer lock itself, not only guard behind it: WithAuth lets a console token through on the
	// six panel routes and nowhere else.
	for _, c := range []struct{ verb, path string }{
		{http.MethodPost, "/api/admin/orders/list"},
		{http.MethodGet, "/api/admin/accounts/me"},
		{http.MethodPost, "/api/admin/ai/voice"},
		{http.MethodPost, "/api/admin/ai/providers"},
	} {
		if srv.consoleTokenToPanel(httptest.NewRequest(c.verb, c.path, nil), op) {
			t.Errorf("WithAuth lets a console token through on %s %s", c.verb, c.path)
		}
	}
	if !srv.consoleTokenToPanel(httptest.NewRequest(http.MethodGet, "/api/admin/ai/providers", nil), op) {
		t.Error("WithAuth stops a console token on the panel")
	}
	if srv.consoleTokenToPanel(httptest.NewRequest(http.MethodGet, "/api/admin/ai/providers", nil), owner) {
		t.Error("the console exception admits a team token")
	}
	// The team token still opens its own methods through the same stack.
	if got := doREST(t, hs, http.MethodPost, "/api/admin/orders/list", "{}", owner, teamOneOrigin); got.code == http.StatusUnauthorized {
		t.Errorf("team owner on ListOrders: %+v, want past WithAuth", got)
	}

	// The console token is still checked whole behind WithAuth: no second step → 401; a garbage token
	// on a panel route → 401; no token → 401.
	weak := teamToken(t, srv, authjwt.TeamClaims{Audience: authjwt.AudConsole, UserID: 42})
	for name, tok := range map[string]string{"no second step": weak, "garbage": "x.y.z", "none": ""} {
		if got := doREST(t, hs, http.MethodGet, "/api/admin/ai/providers", "", tok, console); got.code != http.StatusUnauthorized {
			t.Errorf("%s: %+v, want 401", name, got)
		}
	}
	if n := stub.reached.Load(); n != int32(len(panelREST)) {
		t.Fatalf("a refused call reached the panel (%d)", n)
	}
}

// Teams mode off: WithAuth makes no console exception (there is no console).
func TestConsolePanelOverHTTPModeOff(t *testing.T) {
	srv := newEdgeServer(t, nil)
	if srv.consoleTokenToPanel(httptest.NewRequest(http.MethodGet, "/api/admin/ai/providers", nil),
		teamToken(t, srv, authjwt.TeamClaims{Handle: "im", Audience: authjwt.AudConsole, UserID: 42, SecondStep: true})) {
		t.Fatal("mode off: a console token passed WithAuth")
	}
}

// consoleRoutes is exactly the google.api.http rules of the rbac.ConsoleOnly methods.
func TestConsoleRoutesAreTheProtoRules(t *testing.T) {
	sd := pb_admin.File_admin_admin_proto.Services().ByName("AdminService")
	if sd == nil {
		t.Fatal("no AdminService descriptor")
	}
	var got []consoleRoute
	ms := sd.Methods()
	for i := 0; i < ms.Len(); i++ {
		m := ms.Get(i)
		if !rbac.ConsoleOnly("/admin.AdminService/" + string(m.Name())) {
			continue
		}
		rule, _ := proto.GetExtension(m.Options(), annotations.E_Http).(*annotations.HttpRule)
		if rule == nil {
			t.Fatalf("%s: no http rule", m.Name())
		}
		switch p := rule.GetPattern().(type) {
		case *annotations.HttpRule_Get:
			got = append(got, consoleRoute{http.MethodGet, p.Get})
		case *annotations.HttpRule_Put:
			got = append(got, consoleRoute{http.MethodPut, p.Put})
		case *annotations.HttpRule_Post:
			got = append(got, consoleRoute{http.MethodPost, p.Post})
		case *annotations.HttpRule_Patch:
			got = append(got, consoleRoute{http.MethodPatch, p.Patch})
		case *annotations.HttpRule_Delete:
			got = append(got, consoleRoute{http.MethodDelete, p.Delete})
		default:
			t.Fatalf("%s: rule %v", m.Name(), rule)
		}
		if len(rule.GetAdditionalBindings()) != 0 {
			t.Fatalf("%s: additional bindings are not in consoleRoutes", m.Name())
		}
	}
	if len(got) != len(consoleRoutes) {
		t.Fatalf("proto rules %v, consoleRoutes %v", got, consoleRoutes)
	}
	for _, g := range got {
		found := false
		for _, c := range consoleRoutes {
			found = found || c == g
		}
		if !found {
			t.Errorf("proto rule %v is not in consoleRoutes", g)
		}
	}
}

func TestIsConsoleRoute(t *testing.T) {
	for _, tc := range []struct {
		verb, path string
		want       bool
	}{
		{http.MethodGet, "/api/admin/ai/providers", true},
		{http.MethodPatch, "/api/admin/ai/providers/openrouter", true},
		{http.MethodPut, "/api/admin/ai/providers/openrouter/key", true},
		{http.MethodPut, "/api/admin/ai/routes/chat.voice_markdown", true},
		{http.MethodGet, "/api/admin/ai/spend", true},
		{http.MethodPut, "/api/admin/ai/defaults", true},
		{http.MethodGet, "/api/admin/ai/voice", false},
		{http.MethodPost, "/api/admin/ai/providers", false},
		{http.MethodPatch, "/api/admin/ai/providers/", false},
		{http.MethodPatch, "/api/admin/ai/providers/a/b", false},
		{http.MethodGet, "/api/admin/ai/providers/", false},
		{http.MethodGet, "/api/admin/orders", false},
		{http.MethodGet, "/admin/ai/providers", false},
	} {
		if got := isConsoleRoute(tc.verb, tc.path); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.verb, tc.path, got, tc.want)
		}
	}
}
