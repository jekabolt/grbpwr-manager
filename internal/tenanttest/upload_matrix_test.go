package tenanttest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// uploadRoutes are the admin routes that are not gRPC methods and write into a team: a file, a
// preview, an archive, a direct-upload presign and the rows of files uploaded straight into the
// bucket. app.go wraps each in WithAdminAuthz (the admin chain) behind the binder's middleware,
// the gRPC matrix above never sees them (teams-guard, 06.12).
var uploadRoutes = []string{
	"/api/files/upload",
	"/api/files/{id}/preview",
	"/api/techcard-archive/upload",
	"/api/uploads/presign",
	"/api/files/upload-complete",
	"/api/content/image-complete",
	"/api/techcard-archive/upload-complete",
}

type uploadOutcome struct {
	code    int
	body    string
	reached bool
	team    tenant.Team
}

// upload POSTs to route through binder middleware → WithAdminAuthz → a spy in place of the handler
// (nothing is written), the production order.
func (x *harness) upload(route string, c caller) uploadOutcome {
	var o uploadOutcome
	r := chi.NewRouter()
	r.Use(x.b.Middleware)
	r.Method(http.MethodPost, route, x.auth.WithAdminAuthz(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.reached = true
		o.team, _ = tenant.From(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})))
	req := httptest.NewRequest(http.MethodPost, strings.ReplaceAll(route, "{id}", "1"), strings.NewReader("{}"))
	req.Header.Set(authsrv.AuthMetadataKey, "Bearer "+c.token)
	req.Header.Set("X-Team", c.xteam)
	req.Header.Set("Origin", c.origin)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	o.code, o.body = rec.Code, strings.TrimSpace(rec.Body.String())
	return o
}

func uploadRefused(t *testing.T, label string, o uploadOutcome, code int, msg string) {
	t.Helper()
	if o.reached {
		t.Errorf("%s: handler reached (team %d)", label, o.team.ID)
		return
	}
	if o.code != code || (msg != "" && !strings.Contains(o.body, msg)) {
		t.Errorf("%s: %d %s, want %d %q", label, o.code, o.body, code, msg)
	}
}

// TestUploadIsolation: an upload into another team (named by X-Team or by its origin, or with a
// token for a team the account is not in) and an upload into a suspended or deleted team never
// reach the handler; each team's own upload runs as that team.
func TestUploadIsolation(t *testing.T) {
	x := setup(t)
	ctx := context.Background()

	byXTeam := x.asA()
	byXTeam.xteam = slugB
	byOrigin := x.asA()
	byOrigin.origin = "https://" + slugB + "." + baseDomain
	noMember := x.asA()
	noMember.token = x.tokBAsOne

	for _, route := range uploadRoutes {
		for _, tc := range []struct {
			c  caller
			id int64
		}{{x.asA(), 1}, {x.asB(), 2}} {
			if o := x.upload(route, tc.c); !o.reached || o.team.ID != tc.id {
				t.Errorf("%s as team %d: reached=%v team=%d %d %s", route, tc.id, o.reached, o.team.ID, o.code, o.body)
			}
		}
		uploadRefused(t, route+" A token, X-Team B", x.upload(route, byXTeam), http.StatusForbidden, "forbidden")
		uploadRefused(t, route+" A token, B origin", x.upload(route, byOrigin), http.StatusUnauthorized, "")
		uploadRefused(t, route+" token for a team without membership", x.upload(route, noMember), http.StatusUnauthorized, "")
	}

	// B suspended: every upload is 403 team_read_only before its handler; A is untouched.
	if err := x.ctl.SetTeamReadOnly(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	x.b.InvalidateTeam(2)
	restore := func() {
		_, _ = x.ctl.DB().ExecContext(ctx, `UPDATE team SET status = 'active', deleted_at = NULL, purge_at = NULL, deleted_from = NULL WHERE id = 2`)
		x.b.InvalidateTeam(2)
	}
	t.Cleanup(restore)
	for _, route := range uploadRoutes {
		uploadRefused(t, route+" on suspended B", x.upload(route, x.asB()), http.StatusForbidden, "team_read_only")
		if o := x.upload(route, x.asA()); !o.reached || o.team.ID != 1 {
			t.Errorf("%s: A refused while B suspended: %d %s", route, o.code, o.body)
		}
	}

	// B deleted (the 30-day window): its sessions are no longer honoured at all.
	if _, err := x.ctl.DB().ExecContext(ctx, `UPDATE team SET status = 'deleted', deleted_at = UTC_TIMESTAMP(3),
 purge_at = UTC_TIMESTAMP(3) + INTERVAL 30 DAY, deleted_from = 'active' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	x.b.InvalidateTeam(2)
	for _, route := range uploadRoutes {
		uploadRefused(t, route+" on deleted B", x.upload(route, x.asB()), http.StatusUnauthorized, "")
	}

	restore()
	for _, route := range uploadRoutes {
		if o := x.upload(route, x.asB()); !o.reached || o.team.ID != 2 {
			t.Errorf("%s as B after restore: %d %s", route, o.code, o.body)
		}
	}
}
