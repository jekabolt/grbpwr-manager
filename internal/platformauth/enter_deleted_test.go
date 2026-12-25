package platformauth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestEnterWorkspaceDeletedTeam (teams D1b, found end to end on beta): a member signed in at the root
// asks for a workspace entry into their team after it was deleted. No code is issued and no email_token
// row is written; the answer is the same no-access a non-member gets. Also when this instance's
// directory still holds the team as active (a delete made by another instance): the store refuses
// under the team-row lock. A code issued before the delete does not come back with a restore.
func TestEnterWorkspaceDeletedTeam(t *testing.T) {
	f := newFlow(t)
	ctx := context.Background()
	const pw = "Member-Pass-7712"
	hash, err := f.svc.d.Hasher.HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{ // the first takes the hash
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (701, 'del7@x.io', 'del7', ?, 'active')`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (70, 'gone-soon', 'Gone Soon', 'lk_t_gone0070', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (70, 701, 'owner', 'active')`,
	} {
		var args []any
		if strings.Contains(q, "?") {
			args = []any{hash}
		}
		if _, err := f.st.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sctx := ctxFrom("10.0.7.1", "")
	si, err := f.svc.SignIn(sctx, &auth.SignInRequest{Login: "del7@x.io", Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_ROOT})
	if err != nil {
		t.Fatal(err)
	}
	f.teams.ensured["del7"] = nil
	issue := func(slug string) (*auth.EnterWorkspaceResponse, error) {
		return f.svc.EnterWorkspace(sctx, si.GetToken(), &auth.EnterWorkspaceRequest{TeamSlug: slug})
	}
	tokens := func() (all, live int) {
		t.Helper()
		if err := f.st.DB().QueryRow(`SELECT COUNT(*), COALESCE(SUM(revoked_at IS NULL), 0) FROM user_session
WHERE team_id = 70 AND aud = 'team'`).Scan(&all, &live); err != nil {
			t.Fatal(err)
		}
		return all, live
	}
	if ih, err := issue("gone-soon"); err != nil || ih.GetToken() == "" {
		t.Fatalf("workspace entry into the live team: %v %v", ih, err)
	}
	_, noAccess := issue("no-such-team")
	if status.Code(noAccess) != codes.PermissionDenied {
		t.Fatalf("non-member answer: %v", noAccess)
	}

	if _, err := f.st.DeleteTeam(ctx, 70, f.clock, platformstore.DeleteRetention); err != nil {
		t.Fatal(err)
	}
	if all, live := tokens(); all != 1 || live != 0 {
		t.Fatalf("after delete: %d workspace entrys, %d live (the earlier code is consumed)", all, live)
	}
	ih, err := issue("gone-soon")
	if err == nil || err.Error() != noAccess.Error() || ih.GetToken() != "" {
		t.Fatalf("workspace entry into a deleted team: %v %v, want %v", ih, err, noAccess)
	}
	if all, _ := tokens(); all != 1 {
		t.Fatalf("a workspace entry row was written for a deleted team: %d", all)
	}

	// Restored: the code from before the delete stays dead.
	if _, err := f.st.RestoreTeam(ctx, 70, f.clock); err != nil {
		t.Fatal(err)
	}
	if _, live := tokens(); live != 0 {
		t.Fatalf("a workspace entry came back with the restore: %d live", live)
	}
	// A delete in flight on another instance: the slug still resolves here and the membership read
	// (no lock) still sees the team active, because the delete holds the team row and has not
	// committed. Only the store's team-row lock stands between the request and a code: the issue
	// must wait for the delete and then refuse with the same answer. (The old version of this check
	// committed the delete first, so the unlocked membership read already refused and the check
	// passed with the store lock removed — teams-guard, 06.12.)
	if tm, err := f.st.Directory().BySlug(ctx, "gone-soon"); err != nil || tm.ID != 70 {
		t.Fatalf("warm the directory: %+v %v", tm, err)
	}
	del, err := f.st.DB().BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = del.Rollback() }()
	var cur string
	if err := del.Get(&cur, `SELECT status FROM team WHERE id = 70 FOR UPDATE`); err != nil || cur != "active" {
		t.Fatalf("lock the team: %q %v", cur, err)
	}
	if _, err := del.Exec(`UPDATE team SET status = 'deleted', deleted_at = UTC_TIMESTAMP(3),
 purge_at = UTC_TIMESTAMP(3) + INTERVAL 30 DAY, deleted_from = 'active' WHERE id = 70`); err != nil {
		t.Fatal(err)
	}
	type issued struct {
		ih  *auth.EnterWorkspaceResponse
		err error
	}
	done := make(chan issued, 1)
	go func() {
		ih, err := issue("gone-soon")
		done <- issued{ih, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("workspace entry did not wait for the delete holding the team row: %v %v", r.ih, r.err)
	case <-time.After(400 * time.Millisecond):
	}
	if err := del.Commit(); err != nil {
		t.Fatal(err)
	}
	var r issued
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("workspace entry still waits after the delete committed")
	}
	if r.err == nil || r.err.Error() != noAccess.Error() || r.ih.GetToken() != "" {
		t.Fatalf("workspace entry racing a delete: %v %v, want %v", r.ih, r.err, noAccess)
	}
	if all, _ := tokens(); all != 1 {
		t.Fatalf("a workspace entry row was written while the delete held the team: %d", all)
	}
}
