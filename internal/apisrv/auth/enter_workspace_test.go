package auth

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard/pkgdb"
	pb "github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

func entryServer(t *testing.T, st *platformstore.Store, edge *fakeEdge) *Server {
	t.Helper()
	s := newEdgeServer(t, edge)
	t.Cleanup(s.StopRateLimiter)
	s.adminRepository = &teamAdmins{rows: map[string]*entity.AdminAccount{
		"anna": {Admin: entity.Admin{Id: 1, Username: "anna", IsSuper: true}},
	}}
	s.SetPlatform(st, platformstore.Config{BaseDomain: "lekalo.studio", TokenPepper: strings.Repeat("x", 40), SignupMXCheck: "false"})
	return s
}

func TestEnterWorkspaceBearers(t *testing.T) {
	s := entryServer(t, &platformstore.Store{}, newEdge())
	for name, token := range map[string]string{
		"missing": "", "malformed": "invalid", "legacy": legacyToken(t, s),
		"console":  teamToken(t, s, jwt.TeamClaims{Audience: jwt.AudConsole, SecondStep: true}),
		"team":     teamToken(t, s, jwt.TeamClaims{Audience: jwt.AudTeam, TeamID: 7}),
		"operator": teamToken(t, s, jwt.TeamClaims{Audience: jwt.AudTeam, TeamID: 7, Operator: true}),
	} {
		md := metadata.Pairs("x-team", "acme")
		if token != "" {
			md.Set(AuthMetadataKey, "Bearer "+token)
		}
		resp, err := s.EnterWorkspace(metadata.NewIncomingContext(t.Context(), md), &pb.EnterWorkspaceRequest{TeamSlug: "acme"})
		if resp != nil || status.Code(err) != codes.Unauthenticated || status.Convert(err).Message() != "sign_in_again" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Use the generated gateway in process, with authJSONGateway's metadata matcher.
func postEntry(t *testing.T, s *Server, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := runtime.NewServeMux(runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
		if key == AuthMetadataKey {
			return key, true
		}
		return runtime.DefaultHeaderMatcher(key)
	}))
	if err := pb.RegisterAuthServiceHandlerServer(t.Context(), mux, s); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/workspace/enter", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Grpc-Metadata-X-Team", "acme")
	if token != "" {
		req.Header.Set(AuthMetadataKey, "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestEnterWorkspaceHTTP(t *testing.T) {
	s := entryServer(t, &platformstore.Store{}, newEdge())
	root := teamToken(t, s, jwt.TeamClaims{Audience: jwt.AudRoot})
	for _, tc := range []struct {
		token, body string
		code        int
		key         string
	}{
		{"", `{"team_slug":"acme"}`, 401, "sign_in_again"},
		{root, `{"team_slug":"--"}`, 400, "bad_team"},
		{root, `{}`, 400, "bad_team"}, // X-Team cannot supply the target.
	} {
		rec := postEntry(t, s, tc.token, tc.body)
		var out struct{ Message string }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != tc.code || out.Message != tc.key {
			t.Errorf("POST entry: %d %q, %v", rec.Code, out.Message, err)
		}
	}
}

func TestEnterWorkspaceTeamHeader(t *testing.T) {
	if os.Getenv("MYSQL_HOST") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI set but MYSQL_HOST empty")
		}
		t.Skip("no test MySQL (run through test-db.sh)")
	}
	dsn, err := pkgdb.DSN(sql.Open, "auth_entry")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	st, err := platformstore.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.EnsureTeamOne(ctx, "grbpwr_test", []platformstore.TeamOneAdmin{{Username: "anna", PasswordHash: "h", Super: true}}); err != nil {
		t.Fatal(err)
	}
	u, err := st.UserByLogin(ctx, "anna")
	if err != nil {
		t.Fatal(err)
	}
	const rootSID = "entryroot00000000000000000000000"
	if err := st.CreateSession(ctx, rootSID, u.ID, 0, platformstore.SessionRoot, u.CredGen, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge := newEdge()
	s := entryServer(t, st, edge)
	root := teamToken(t, s, jwt.TeamClaims{Audience: jwt.AudRoot, UserID: u.ID, Handle: u.Handle, SessionID: rootSID})
	rec := postEntry(t, s, root, `{"team_slug":" GRBPWR "}`) // Stray X-Team: acme.
	var out pb.EnterWorkspaceResponse
	if err := protojson.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || out.GetTeam().GetSlug() != "grbpwr" {
		t.Fatalf("entry: HTTP %d, %v", rec.Code, err)
	}
	claims, err := jwt.VerifyTeamToken(s.JwtAuth, out.GetToken(), &jwt.Expectations{Audience: jwt.AudTeam})
	if err != nil || claims.TeamID != tenant.TeamOneID {
		t.Fatalf("wrong workspace: %v", err)
	}
	edge.sessions[claims.SessionID] = true
	call := func(slug string) error {
		_, err := callAdminAs(s, readMethod, out.GetToken(), "", "api.lekalo.studio", slug)
		return err
	}
	if err := call("grbpwr"); err != nil {
		t.Fatalf("matching team: %v", err)
	}
	if err := call("acme"); status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != msgTeamMismatch {
		t.Fatalf("foreign team: %v", err)
	}
	edge.features[1] = feature.Effective(1, tenant.ProfileAll, nil)
	edge.features[1][feature.Orders] = false
	if err := call("grbpwr"); status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != msgFeatureOff {
		t.Fatalf("disabled feature: %v", err)
	}
}
