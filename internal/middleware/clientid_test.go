package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc/metadata"
)

// Measured on beta, 2026-12-19 (PR #174 review), before this fix: 20 requests to the
// unauthenticated /api/p/{token} route, half with a forged X-Forwarded-For, read back
// from the app's "pattern access denied" log lines.
//
//   - The DO edge sends a ONE-element XFF (the client) on the raw HTTP request, and the
//     peer (RemoteAddr) is a DO ingress address, one of several. With hops=1 an honest
//     request on a raw HTTP route (/api/p, the OAuth start and callback, file links)
//     fell back to the ingress address: clients shared a few buckets.
//   - A forged XFF on that route arrived as "<forged>, <client>" and the forged value
//     was selected.
//   - A gRPC method reached through the REST gateway saw "<original XFF>, <ingress>"
//     (grpc-gateway appends the peer on its loopback call), so the same hops=1 selected
//     the client there, forged header or not.
//
// The fix appends a non-loopback peer to the chain, so both paths evaluate
// "<…forged>, <client>, <ingress>". TestClientIPBehindTheEdge pins both paths with the
// real gateway annotation; TestGetClientIPHopMath pins the arithmetic.

const (
	testClient  = "203.0.113.7"   // the real client the edge saw
	testIngress = "10.244.3.17"   // the DO ingress, the app's peer on a raw request
	testForged  = "198.51.100.9"  // a value the client wrote itself
	testForged2 = "198.51.100.10" // a second one
	testLAN     = "192.168.1.20"  // a local run's browser on the LAN, no proxy
	testOwnPort = ":41000"
)

// edgeRequest is what the DO edge hands the app: the client's own X-Forwarded-For lines
// (if any) with the client appended, from an ingress peer.
func edgeRequest(clientXFF []string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/p/x", nil)
	r.RemoteAddr = testIngress + ":5000"
	switch len(clientXFF) {
	case 0:
		r.Header.Set("X-Forwarded-For", testClient)
	default:
		for i, v := range clientXFF {
			if i == len(clientXFF)-1 {
				v += ", " + testClient
			}
			r.Header.Add("X-Forwarded-For", v)
		}
	}
	return r
}

// gatewayCall is the request the REST gateway makes on the client's behalf: grpc-gateway's
// own annotation of the outer request, sent back to this server over loopback.
func gatewayCall(t *testing.T, outer *http.Request, loopback string) *http.Request {
	t.Helper()
	ctx, err := runtime.AnnotateContext(context.Background(), runtime.NewServeMux(), outer, "/admin.AdminService/X")
	if err != nil {
		t.Fatal(err)
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	inner := httptest.NewRequest(http.MethodPost, "/admin.AdminService/X", nil)
	inner.RemoteAddr = loopback
	for _, v := range md.Get("x-forwarded-for") {
		inner.Header.Add("X-Forwarded-For", v)
	}
	return inner
}

// throughMiddleware is what a handler reads: ClientIdentifier's context value.
func throughMiddleware(r *http.Request) string {
	var got string
	ClientIdentifier(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = GetClientIP(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), r)
	return got
}

func TestClientIPBehindTheEdge(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(1)

	headers := []struct {
		name string
		xff  []string
	}{
		{"no header", nil},
		{"forged one address", []string{testForged}},
		{"forged two addresses", []string{testForged + ", " + testForged2}},
		{"forged two lines", []string{testForged, testForged2}},
		{"junk", []string{"not-an-ip, ;;, " + testForged + ":80"}},
		{"empty entries", []string{" , ,"}},
	}
	for _, h := range headers {
		t.Run("raw handler/"+h.name, func(t *testing.T) {
			if got := ClientIPFromRequest(edgeRequest(h.xff)); got != testClient {
				t.Errorf("ClientIPFromRequest = %q, want the client %q", got, testClient)
			}
			if got := throughMiddleware(edgeRequest(h.xff)); got != testClient {
				t.Errorf("GetClientIP = %q, want the client %q", got, testClient)
			}
		})
		for _, lo := range []string{"127.0.0.1" + testOwnPort, "[::1]" + testOwnPort, "[::ffff:127.0.0.1]" + testOwnPort} {
			t.Run("gateway "+lo+"/"+h.name, func(t *testing.T) {
				// The outer REST request passes ClientIdentifier too: the gateway's own
				// limiter and the gRPC method must see the same client.
				if got := throughMiddleware(edgeRequest(h.xff)); got != testClient {
					t.Errorf("outer GetClientIP = %q, want %q", got, testClient)
				}
				if got := throughMiddleware(gatewayCall(t, edgeRequest(h.xff), lo)); got != testClient {
					t.Errorf("gRPC GetClientIP = %q, want the client %q", got, testClient)
				}
			})
		}
	}
}

// A local run with no proxy: the peer is the whole chain.
func TestClientIPLocalRunNoProxy(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(1)

	for _, peer := range []string{testLAN, "127.0.0.1", "::1"} {
		r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
		r.RemoteAddr = peer + testOwnPort
		if peer == "::1" {
			r.RemoteAddr = "[::1]" + testOwnPort
		}
		if got := throughMiddleware(r); got != peer {
			t.Errorf("raw from %s: %q", peer, got)
		}
	}
	// Through the gateway on a local run the gRPC side sees the loopback dial, as it did
	// before this fix (one bucket on a developer's machine).
	outer := httptest.NewRequest(http.MethodPost, "/api/admin/x", nil)
	outer.RemoteAddr = "127.0.0.1:52000"
	if got := throughMiddleware(gatewayCall(t, outer, "127.0.0.1"+testOwnPort)); got != "127.0.0.1" {
		t.Errorf("gateway on a local run: %q", got)
	}
}

func TestGetClientIPHopMath(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(1)

	cases := []struct {
		name       string
		xff        string
		remoteAddr string
		want       string
	}{
		{name: "one element from a non-loopback peer picks the element", xff: testClient,
			remoteAddr: testIngress + ":5000", want: testClient},
		{name: "two elements from loopback pick the left one", xff: testClient + ", " + testIngress,
			remoteAddr: "127.0.0.1:5000", want: testClient},
		{name: "one element from loopback falls back to the peer", xff: testClient,
			remoteAddr: "127.0.0.1:5000", want: "127.0.0.1"},
		{name: "no xff uses RemoteAddr", remoteAddr: "198.51.100.4:1234", want: "198.51.100.4"},
		{name: "invalid selected entry falls back", xff: "not-an-ip",
			remoteAddr: testIngress + ":5000", want: testIngress},
		{name: "spaces are trimmed", xff: "  " + testClient + " ,  " + testIngress + " ",
			remoteAddr: "127.0.0.1:5000", want: testClient},
		{name: "bare RemoteAddr host", remoteAddr: "198.51.100.4", want: "198.51.100.4"},
		{name: "IPv4-in-IPv6 ingress peer is appended", xff: testForged + ", " + testClient,
			remoteAddr: "[::ffff:" + testIngress + "]:5000", want: testClient},
		{name: "IPv6 ingress peer is appended", xff: testForged + ", " + testClient,
			remoteAddr: "[2001:db8::17]:5000", want: testClient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
			r.RemoteAddr = c.remoteAddr
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if got := ClientIPFromRequest(r); got != c.want {
				t.Fatalf("ClientIPFromRequest = %q, want %q", got, c.want)
			}
		})
	}
}

// TestSetTrustedProxyHopsIgnoresNonPositive locks the anti-footgun: a zero/negative
// configuration must not disable spoofing protection by selecting the left-most entry.
func TestSetTrustedProxyHopsIgnoresNonPositive(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(2)
	SetTrustedProxyHops(0)
	SetTrustedProxyHops(-3)

	r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
	r.RemoteAddr = testIngress + ":5000"
	r.Header.Set("X-Forwarded-For", testForged+", "+testClient)
	// A non-positive value does not merely fail to apply — it restores the secure
	// DEFAULT (one hop), so the entry one from the right wins, never the left-most
	// (attacker-controllable) one.
	if got := ClientIPFromRequest(r); got != testClient {
		t.Fatalf("non-positive hops must fall back to the default, got %q", got)
	}
}

// SECURITY_TRUST_PROXY_HOPS keeps its meaning: two trusted hops skip two from the right
// of the same chain.
func TestTrustedProxyHopsTwo(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(2)
	r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
	r.RemoteAddr = testIngress + ":5000"
	r.Header.Set("X-Forwarded-For", testForged+", "+testClient+", 10.0.0.2")
	if got := ClientIPFromRequest(r); got != testClient {
		t.Fatalf("hops=2: %q, want %q", got, testClient)
	}
}
