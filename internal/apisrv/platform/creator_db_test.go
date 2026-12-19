package platform

import (
	"context"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSetTeamCreator: the console records team #1's creator (it predates the record): operators
// only, an active owner only, audited once per change, the members answered with the creator marked.
func TestSetTeamCreator(t *testing.T) {
	st := freshStore(t)
	s := newSrv(st)
	exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES (?, 101, 'member', 'active')`, tenant.TeamOneID)
	req := func(handle string) *pb_admin.SetTeamCreatorRequest {
		return &pb_admin.SetTeamCreatorRequest{TeamSlug: tenant.TeamOneSlug, Handle: handle}
	}
	code := func(err error) codes.Code { return status.Code(err) }

	if _, err := s.SetTeamCreator(context.Background(), req("boss")); code(err) != codes.Unauthenticated {
		t.Fatalf("no operator: %v", err)
	}
	if _, err := s.SetTeamCreator(opCtx(), req("")); code(err) != codes.InvalidArgument {
		t.Fatalf("no handle: %v", err)
	}
	if _, err := s.SetTeamCreator(opCtx(), req("ann")); code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "not_owner" {
		t.Fatalf("a member as creator: %v", err)
	}
	if _, err := s.SetTeamCreator(opCtx(), &pb_admin.SetTeamCreatorRequest{TeamSlug: "nope", Handle: "boss"}); code(err) != codes.NotFound {
		t.Fatalf("unknown team: %v", err)
	}
	res, err := s.SetTeamCreator(opCtx(), req(" Boss "))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range res.Members {
		if m.Creator != (m.Handle == "boss") {
			t.Fatalf("creator flag of %s: %v", m.Handle, m.Creator)
		}
	}
	// The same person again is no change: no second audit line.
	if _, err := s.SetTeamCreator(opCtx(), req("boss")); err != nil {
		t.Fatal(err)
	}
	var n int
	var detail string
	if err := st.DB().Get(&n, `SELECT COUNT(*) FROM platform_audit WHERE action = 'team_creator' AND team_id = ? AND actor_user_id = 103`, tenant.TeamOneID); err != nil || n != 1 {
		t.Fatalf("audit lines %d %v", n, err)
	}
	if err := st.DB().Get(&detail, `SELECT CAST(detail AS CHAR) FROM platform_audit WHERE action = 'team_creator'`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, `"handle": "boss"`) || !strings.Contains(detail, `"previous": ""`) {
		t.Fatalf("audit detail %s", detail)
	}
	got, err := s.GetTeam(opCtx(), &pb_admin.GetTeamRequest{TeamSlug: tenant.TeamOneSlug})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got.Members {
		if m.Creator != (m.Handle == "boss") {
			t.Fatalf("GetTeam creator flag of %s: %v", m.Handle, m.Creator)
		}
	}
}
