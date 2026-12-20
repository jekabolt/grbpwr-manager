package auth

import (
	"net/http"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
)

// consoleRoute is one REST route of a console-only AdminService method (rbac.ConsoleOnly): the
// HTTP verb and the gateway path template, `{name}` standing for one path segment.
type consoleRoute struct {
	verb, template string
}

// consoleRoutes are the REST spellings of the AI providers panel — the six rbac.ConsoleOnly
// methods, as their google.api.http rules in admin.proto say (TestConsoleRoutesAreTheProtoRules
// pins this list to the descriptor, so a new or moved route cannot drift past it).
var consoleRoutes = []consoleRoute{
	{http.MethodGet, "/api/admin/ai/providers"},
	{http.MethodPatch, "/api/admin/ai/providers/{provider_key}"},
	{http.MethodPut, "/api/admin/ai/providers/{provider_key}/key"},
	{http.MethodPut, "/api/admin/ai/defaults"},
	{http.MethodPut, "/api/admin/ai/routes/{purpose}"},
	{http.MethodGet, "/api/admin/ai/spend"},
}

// isConsoleRoute says whether an HTTP request is one of consoleRoutes: same verb, same number of
// segments, every literal segment equal, every `{name}` a non-empty segment.
func isConsoleRoute(verb, path string) bool {
	segs := strings.Split(path, "/")
	for _, rt := range consoleRoutes {
		if rt.verb != verb {
			continue
		}
		want := strings.Split(rt.template, "/")
		if len(want) != len(segs) {
			continue
		}
		ok := true
		for i, w := range want {
			if strings.HasPrefix(w, "{") && strings.HasSuffix(w, "}") {
				if segs[i] == "" {
					ok = false
					break
				}
				continue
			}
			if w != segs[i] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// consoleTokenToPanel is WithAuth's one exception in teams mode: a valid console token (aud=console,
// not legacy) on a consoleRoutes route goes on to the gateway, where guard runs consoleAdminChain —
// second step, live session, active operator, and the exact gRPC method being console-only. Only
// the token's signature, expiry and audience are read here; nothing else is decided. Any other
// /admin route keeps WithAuth's team-token rule, so a console token opens nothing else there.
func (s *Server) consoleTokenToPanel(r *http.Request, token string) bool {
	if !s.teamsMode() || !isConsoleRoute(r.Method, r.URL.Path) {
		return false
	}
	claims, err := jwt.VerifyTeamToken(s.JwtAuth, token, &jwt.Expectations{Audience: jwt.AudConsole})
	return err == nil && !claims.Legacy && claims.Audience == jwt.AudConsole
}
