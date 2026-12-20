package platformstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

func securitySID(n int) string { return fmt.Sprintf("sec%029d", n) }

func TestSignOutAccountRequiresLivePresentedSessionAndMembership(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	const userID, teamID = 801, 81
	rootSID, teamSID, staleSID := securitySID(1), securitySID(2), securitySID(3)
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status, created_at)
VALUES (?, 'signout@example.test', 'signout-user', 'hash', 'active', ?)`, userID, now)
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status)
VALUES (?, 'signout-team', 'Signout Team', 'lkb_t_signout1', 'active')`, teamID)
	s23Exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES (?, ?, 'member', 'active')`, teamID, userID)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES
 (?, ?, NULL, 'root', ?, ?), (?, ?, ?, 'team', ?, ?)`,
		rootSID, userID, now, now, teamSID, userID, teamID, now, now)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, revoked_at) VALUES
 (?, ?, ?, 'team', ?, ?, ?)`, staleSID, userID, teamID, now, now, now)

	stale, err := st.SignOutAccount(ctx, platformstore.AccountSignOut{
		UserID: userID, SID: staleSID, TeamID: teamID, Audience: platformstore.SessionTeam,
	}, now.Add(time.Second))
	if err != nil || stale.Valid {
		t.Fatalf("revoked session sign-out = %+v, %v", stale, err)
	}
	if _, err := st.DB().Exec(`UPDATE team_member SET status = 'removed' WHERE team_id = ? AND user_id = ?`, teamID, userID); err != nil {
		t.Fatal(err)
	}
	removed, err := st.SignOutAccount(ctx, platformstore.AccountSignOut{
		UserID: userID, SID: teamSID, TeamID: teamID, Audience: platformstore.SessionTeam,
	}, now.Add(2*time.Second))
	if err != nil || removed.Valid {
		t.Fatalf("removed membership sign-out = %+v, %v", removed, err)
	}
	if got := countRows(t, st, `SELECT credential_gen FROM platform_user WHERE id = ?`, userID); got != 0 {
		t.Fatalf("invalid sign-outs advanced credential generation to %d", got)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, userID); got != 2 {
		t.Fatalf("invalid sign-outs left %d live sessions, want 2", got)
	}

	if _, err := st.DB().Exec(`UPDATE team_member SET status = 'active' WHERE team_id = ? AND user_id = ?`, teamID, userID); err != nil {
		t.Fatal(err)
	}
	valid, err := st.SignOutAccount(ctx, platformstore.AccountSignOut{
		UserID: userID, SID: rootSID, Audience: platformstore.SessionRoot,
	}, now.Add(3*time.Second))
	if err != nil || !valid.Valid || valid.Gen != 1 || len(valid.SIDs) != 2 {
		t.Fatalf("live session sign-out = %+v, %v", valid, err)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, userID); got != 0 {
		t.Fatalf("live account sessions after sign-out = %d", got)
	}
}

func TestCreateSessionCapsRowsPerUser(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	const userID = 802
	if _, err := st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status, created_at)
VALUES (?, 'sessions@example.test', 'sessions-user', 'hash', 'active', ?)`, userID, now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= platformstore.MaxSessionsPerUser+7; i++ {
		if err := st.CreateSession(ctx, securitySID(1000+i), userID, 0, platformstore.SessionRoot, 0,
			now.Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ?`, userID); got != platformstore.MaxSessionsPerUser {
		t.Fatalf("session rows = %d, want cap %d", got, platformstore.MaxSessionsPerUser)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ?`, securitySID(1001)); got != 0 {
		t.Fatal("oldest session survived the per-user cap")
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ?`, securitySID(1000+platformstore.MaxSessionsPerUser+7)); got != 1 {
		t.Fatal("new session was removed by the per-user cap")
	}
}

// The cap never frees a bridged session from its head: past MaxSessionsPerUser the oldest head goes
// with every session opened under it, and a team session whose parent row is gone is refused.
func TestCreateSessionCapEvictsTheWholeChain(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	const userID, teamA, teamB = 803, 83, 84
	headA, bridgedRoot, inB := securitySID(2001), securitySID(2002), securitySID(2003)
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status, created_at)
VALUES (?, 'chain@example.test', 'chain-user', 'hash', 'active', ?)`, userID, now)
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status) VALUES
 (?, 'chain-a', 'Chain A', 'lkb_t_chaina1', 'active'), (?, 'chain-b', 'Chain B', 'lkb_t_chainb1', 'active')`, teamA, teamB)
	s23Exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES (?, ?, 'owner', 'active'), (?, ?, 'owner', 'active')`,
		teamA, userID, teamB, userID)
	// the device's first session (team a), the root the bridge opened from it, and team b entered
	// from that root: all in team a's chain
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, parent_sid) VALUES
 (?, ?, ?, 'team', ?, ?, NULL), (?, ?, NULL, 'root', ?, ?, ?), (?, ?, ?, 'team', ?, ?, ?)`,
		headA, userID, teamA, now, now, bridgedRoot, userID, now.Add(time.Second), now.Add(time.Second), headA,
		inB, userID, teamB, now.Add(2*time.Second), now.Add(2*time.Second), headA)
	if _, ok, err := st.TeamSession(ctx, inB, userID, teamB); err != nil || !ok {
		t.Fatalf("team b before the cap: ok=%v err=%v", ok, err)
	}
	for i := 1; i <= platformstore.MaxSessionsPerUser; i++ {
		if err := st.CreateSession(ctx, securitySID(3000+i), userID, 0, platformstore.SessionRoot, 0,
			now.Add(time.Minute+time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ?`, userID); got > platformstore.MaxSessionsPerUser {
		t.Fatalf("session rows = %d, past the cap %d", got, platformstore.MaxSessionsPerUser)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid IN (?, ?, ?)`, headA, bridgedRoot, inB); got != 0 {
		t.Fatalf("%d rows of the oldest chain survived without each other", got)
	}
	if _, ok, err := st.TeamSession(ctx, inB, userID, teamB); err != nil || ok {
		t.Fatalf("team b after its head was evicted: ok=%v err=%v", ok, err)
	}

	// a team session hanging on a row that is gone (pruned by the old cap) is refused
	orphan := securitySID(2004)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, parent_sid) VALUES
 (?, ?, ?, 'team', ?, ?, ?)`, orphan, userID, teamB, now.Add(2*time.Minute), now.Add(2*time.Minute), securitySID(2999))
	if _, ok, err := st.TeamSession(ctx, orphan, userID, teamB); err != nil || ok {
		t.Fatalf("team session without its parent row: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.TeamSessionChain(ctx, orphan, userID, teamB); err != nil || ok {
		t.Fatalf("team session chain without its parent row: ok=%v err=%v", ok, err)
	}
}
