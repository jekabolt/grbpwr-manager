package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
)

func TestTeamLogoHandlerLimitsEachIP(t *testing.T) {
	s := &Server{rateLimiter: newAuthRateLimiter()}
	t.Cleanup(s.rateLimiter.stop)
	h := s.TeamLogoHandler() // no platform store: allowed requests reach the common 404
	request := func(ip string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/auth/team-logo/acme", nil)
		r = r.WithContext(context.WithValue(r.Context(), middleware.ClientIPKey, ip))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < teamLogoMaxPerIP; i++ {
		if code := request("192.0.2.1"); code != http.StatusNotFound {
			t.Fatalf("request %d = %d, want route response", i+1, code)
		}
	}
	if code := request("192.0.2.1"); code != http.StatusTooManyRequests {
		t.Fatalf("request above per-IP limit = %d, want 429", code)
	}
	if code := request("192.0.2.2"); code != http.StatusNotFound {
		t.Fatalf("other IP = %d, want an independent bucket", code)
	}
}

func TestTeamLogoHandlerUsesTrustedProxyClientIP(t *testing.T) {
	middleware.SetTrustedProxyHops(1)
	t.Cleanup(func() { middleware.SetTrustedProxyHops(1) })
	s := &Server{rateLimiter: newAuthRateLimiter()}
	t.Cleanup(s.rateLimiter.stop)
	h := middleware.ClientIdentifier(s.TeamLogoHandler())
	request := func(client string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/auth/team-logo/acme", nil)
		// The DO edge's shape on a raw route (measured on beta, see middleware/clientid_test.go):
		// XFF is the client, the peer is the ingress.
		r.RemoteAddr = "198.51.100.10:443"
		r.Header.Set("X-Forwarded-For", client)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for range teamLogoMaxPerIP {
		if code := request("192.0.2.10"); code != http.StatusNotFound {
			t.Fatalf("trusted client request = %d", code)
		}
	}
	if code := request("192.0.2.10"); code != http.StatusTooManyRequests {
		t.Fatalf("trusted client above limit = %d, want 429", code)
	}
	if code := request("192.0.2.11"); code != http.StatusNotFound {
		t.Fatalf("independent trusted client = %d", code)
	}
}
