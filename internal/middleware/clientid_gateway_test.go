package middleware_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	pb_frontend "github.com/jekabolt/grbpwr-manager/proto/gen/frontend"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	gwClient  = "203.0.113.7"   // the real client the edge saw
	gwIngress = "10.244.3.17"   // the DO ingress, the app's peer
	gwForged  = "198.51.100.9"  // a value the client wrote itself
	gwForged2 = "198.51.100.10" // a second one
	gwLAN     = "192.168.1.20"  // a browser on the LAN of a local run, no proxy
	gwProxy1  = "10.0.0.2"      // the first of two trusted proxies
)

// heroIP is a FrontendService whose GetHero writes down the client IP its context carries.
type heroIP struct {
	pb_frontend.UnimplementedFrontendServiceServer
	mu  sync.Mutex
	got []string
}

func (h *heroIP) GetHero(ctx context.Context, _ *pb_frontend.GetHeroRequest) (*pb_frontend.GetHeroResponse, error) {
	h.mu.Lock()
	h.got = append(h.got, middleware.GetClientIP(ctx))
	h.mu.Unlock()
	return &pb_frontend.GetHeroResponse{}, nil
}

func (h *heroIP) last(t *testing.T) string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.got) == 0 {
		t.Fatal("the gRPC method never ran")
	}
	return h.got[len(h.got)-1]
}

// app is the production shape of internal/api/http: one h2c handler behind ClientIdentifier
// sends application/grpc to the gRPC server and everything else to the REST gateway, and the
// gateway dials that same listener over loopback. A raw route stands for /api/p and the like.
type app struct {
	handler http.Handler
	hero    *heroIP
	raw     struct{ fromRequest, fromContext string }
}

func startApp(t *testing.T, network, addr string) *app {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("no %s loopback here: %v", addr, err)
	}
	a := &app{hero: &heroIP{}}
	gs := grpc.NewServer()
	pb_frontend.RegisterFrontendServiceServer(gs, a.hero)

	ctx, cancel := context.WithCancel(context.Background())
	mux := runtime.NewServeMux()
	if err := pb_frontend.RegisterFrontendServiceHandlerFromEndpoint(ctx, mux, ln.Addr().String(),
		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}); err != nil {
		t.Fatal(err)
	}
	rest := http.NewServeMux()
	rest.Handle("/api/frontend/", mux)
	rest.HandleFunc("/api/p/", func(w http.ResponseWriter, r *http.Request) {
		a.raw.fromRequest = middleware.ClientIPFromRequest(r)
		a.raw.fromContext = middleware.GetClientIP(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	a.handler = middleware.ClientIdentifier(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.Contains(r.Header.Get("Content-Type"), "application/grpc") {
			gs.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	}))
	hs := &http.Server{Handler: h2c.NewHandler(a.handler, &http2.Server{})}
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = hs.Close()
		gs.Stop()
	})
	return a
}

// fromEdge is the request the DO edge hands the app: the client's own X-Forwarded-For lines
// with the client appended, from an ingress peer.
func fromEdge(path string, clientXFF []string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = gwIngress + ":5000"
	if len(clientXFF) == 0 {
		r.Header.Set("X-Forwarded-For", gwClient)
		return r
	}
	for i, v := range clientXFF {
		if i == len(clientXFF)-1 {
			v += ", " + gwClient
		}
		r.Header.Add("X-Forwarded-For", v)
	}
	return r
}

// The REST gateway path for real: runtime.ServeMux, the generated FrontendService gateway, its
// loopback dial to a gRPC server behind ClientIdentifier, and the method's own context. Next to
// it the raw route on the same handler. Both see the client, whatever the client wrote.
func TestClientIPGatewayAndRawOnTheRealServer(t *testing.T) {
	t.Cleanup(func() { middleware.SetTrustedProxyHops(1) })
	middleware.SetTrustedProxyHops(1)

	headers := []struct {
		name string
		xff  []string
	}{
		{"no header", nil},
		{"forged one address", []string{gwForged}},
		{"forged two addresses", []string{gwForged + ", " + gwForged2}},
		{"forged two lines", []string{gwForged, gwForged2}},
		{"junk", []string{"not-an-ip, ;;, " + gwForged + ":80"}},
	}
	for _, lo := range []struct{ network, addr string }{{"tcp4", "127.0.0.1:0"}, {"tcp6", "[::1]:0"}} {
		a := startApp(t, lo.network, lo.addr)
		for _, h := range headers {
			t.Run(lo.network+"/gateway/"+h.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				a.handler.ServeHTTP(w, fromEdge("/api/frontend/hero", h.xff))
				if w.Code != http.StatusOK {
					t.Fatalf("GET /api/frontend/hero = %d: %s", w.Code, w.Body.String())
				}
				if got := a.hero.last(t); got != gwClient {
					t.Errorf("gRPC method's GetClientIP = %q, want the client %q", got, gwClient)
				}
			})
			t.Run(lo.network+"/raw/"+h.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				a.handler.ServeHTTP(w, fromEdge("/api/p/x", h.xff))
				if w.Code != http.StatusNoContent {
					t.Fatalf("raw route = %d", w.Code)
				}
				if a.raw.fromRequest != gwClient || a.raw.fromContext != gwClient {
					t.Errorf("raw route: ClientIPFromRequest %q, GetClientIP %q, want the client %q",
						a.raw.fromRequest, a.raw.fromContext, gwClient)
				}
			})
		}
		// A local run with no proxy: the browser on this machine, no header; the gRPC side
		// sees the loopback, as it did before the fix.
		t.Run(lo.network+"/gateway/local run", func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/frontend/hero", nil)
			r.RemoteAddr = "127.0.0.1:52000"
			w := httptest.NewRecorder()
			a.handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("GET /api/frontend/hero = %d", w.Code)
			}
			if got := net.ParseIP(a.hero.last(t)); got == nil || !got.IsLoopback() {
				t.Errorf("local run: %v, want loopback", got)
			}
		})
	}
}

// The other hop counts on the same real server. 0 (a local run, no proxy): a
// browser on the LAN that writes X-Forwarded-For itself is still itself, on both
// paths — the gateway appends its own peer and that is what is read. 2 (two
// trusted proxies): two entries from the right on both paths.
func TestClientIPGatewayAndRawOtherHops(t *testing.T) {
	t.Cleanup(func() { middleware.SetTrustedProxyHops(1) })
	a := startApp(t, "tcp4", "127.0.0.1:0")
	send := func(path, remote string, xff ...string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		if path == "/api/frontend/hero" {
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, w.Code)
			}
			return a.hero.last(t)
		}
		return a.raw.fromRequest
	}
	for _, path := range []string{"/api/frontend/hero", "/api/p/x"} {
		middleware.SetTrustedProxyHops(0)
		for _, xff := range [][]string{nil, {gwForged}, {gwForged + ", " + gwForged2}, {gwForged, gwForged2}} {
			if got := send(path, gwLAN+":52000", xff...); got != gwLAN {
				t.Errorf("hops=0 %s, header %q: %q, want the LAN peer", path, xff, got)
			}
		}
		middleware.SetTrustedProxyHops(2)
		if got := send(path, gwIngress+":5000", gwForged+", "+gwClient+", "+gwProxy1); got != gwClient {
			t.Errorf("hops=2 %s: %q, want the client", path, got)
		}
		if got := send(path, gwIngress+":5000", gwForged+", "+gwClient, gwProxy1); got != gwClient {
			t.Errorf("hops=2 %s, two lines: %q, want the client", path, got)
		}
	}
}
