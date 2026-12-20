package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
// "<…forged>, <client>, <ingress>". TestClientIPGatewayAndRawOnTheRealServer
// (clientid_gateway_test.go) runs both paths through a real gateway and gRPC server;
// TestClientIPBehindTheEdge pins the raw shape; TestGetClientIPHopMath the arithmetic.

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
}

// No proxy and a client that writes X-Forwarded-For itself: at 0 hops (the
// setting for a local run) the header is never read, the peer is the client. At
// the default 1 with no proxy in front the header IS believed — why a local run
// sets SECURITY_TRUST_PROXY_HOPS=0.
func TestClientIPNoProxyForgedHeader(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	forged := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
		r.RemoteAddr = testLAN + testOwnPort
		r.Header.Add("X-Forwarded-For", testForged+", "+testForged2)
		r.Header.Add("X-Forwarded-For", testForged)
		return r
	}
	SetTrustedProxyHops(0)
	if got := ClientIPFromRequest(forged()); got != testLAN {
		t.Errorf("hops=0: ClientIPFromRequest = %q, want the peer %q", got, testLAN)
	}
	if got := throughMiddleware(forged()); got != testLAN {
		t.Errorf("hops=0: GetClientIP = %q, want the peer %q", got, testLAN)
	}
	SetTrustedProxyHops(1)
	if got := ClientIPFromRequest(forged()); got != testForged {
		t.Errorf("hops=1 without a proxy believes the header: got %q", got)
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
		{name: "empty RemoteAddr: the header is not read", xff: testForged + ", " + testClient,
			remoteAddr: "", want: ""},
		{name: "malformed RemoteAddr: the header is not read", xff: testForged + ", " + testClient,
			remoteAddr: "nonsense", want: "nonsense"},
		{name: "IPv6 peer with a zone is appended without it", xff: testForged + ", " + testClient,
			remoteAddr: "[fe80::17%en0]:5000", want: testClient},
		{name: "IPv6 peer with a zone, no header: the peer without it",
			remoteAddr: "[fe80::17%en0]:5000", want: "fe80::17"},
		{name: "a zone in the selected entry is dropped", xff: testForged + ", fe80::7%eth0",
			remoteAddr: testIngress + ":5000", want: "fe80::7"},
		{name: "a port in the selected entry: the peer", xff: testForged + ", " + testClient + ":443",
			remoteAddr: testIngress + ":5000", want: testIngress},
		{name: "a bracketed IPv6 with a port in the selected entry: the peer", xff: testForged + ", [2001:db8::7]:443",
			remoteAddr: testIngress + ":5000", want: testIngress},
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

// A negative value restores the secure default (one hop): it never selects the
// left-most (attacker-controllable) entry. 0 is kept: no proxy.
func TestSetTrustedProxyHopsNegativeIsTheDefault(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxyHops(defaultTrustedProxyHops) })
	SetTrustedProxyHops(2)
	SetTrustedProxyHops(-3)

	r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
	r.RemoteAddr = testIngress + ":5000"
	r.Header.Set("X-Forwarded-For", testForged+", "+testClient)
	if got := ClientIPFromRequest(r); got != testClient {
		t.Fatalf("negative hops must fall back to the default, got %q", got)
	}
	SetTrustedProxyHops(0)
	if got := ClientIPFromRequest(r); got != testIngress {
		t.Fatalf("hops=0 is no proxy, the peer; got %q", got)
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
