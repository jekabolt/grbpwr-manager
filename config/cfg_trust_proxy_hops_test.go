package config

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SECURITY_TRUST_PROXY_HOPS (alias TRUST_PROXY_HOPS): unset or empty is 1, as on DO, which sets
// neither; an explicit 0 is no proxy, for a local run; a negative value is 1. The value reaches the
// client-IP middleware: a forged header from a non-proxy peer is read at 1 and ignored at 0.
func TestTrustProxyHopsUnsetIsOneExplicitZeroIsZero(t *testing.T) {
	t.Cleanup(func() { middleware.SetTrustedProxyHops(1) })
	t.Setenv("AUTH_JWT_SECRET", "test-secret")
	seen := func() string {
		r := httptest.NewRequest(http.MethodGet, "/api/p/x", nil)
		r.RemoteAddr = "192.168.1.20:41000"
		r.Header.Set("X-Forwarded-For", "198.51.100.9")
		return middleware.ClientIPFromRequest(r)
	}
	for _, c := range []struct {
		name, primary, alias string
		want                 int
		ip                   string
	}{
		{"empty environment", "", "", 1, "198.51.100.9"},
		{"explicit 0", "0", "", 0, "192.168.1.20"},
		{"explicit 0 by the alias", "", "0", 0, "192.168.1.20"},
		{"explicit 2", "2", "", 2, "192.168.1.20"},
		{"negative", "-1", "", 1, "198.51.100.9"},
		{"back to empty", "", "", 1, "198.51.100.9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SECURITY_TRUST_PROXY_HOPS", c.primary)
			t.Setenv("TRUST_PROXY_HOPS", c.alias)
			cfg, err := LoadConfig("")
			require.NoError(t, err)
			assert.Equal(t, c.want, cfg.Security.TrustProxyHops)
			assert.Equal(t, c.ip, seen(), "what the middleware reads")
		})
	}
}
