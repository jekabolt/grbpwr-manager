package platformstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestRefreshTeamSession (accounts-flow D1): a session a rights change ended is swapped once for a
// live one in the same chain; a live session, a spent one, and one ended (or followed) by removal,
// a password change or a sign-out of the other devices are not.
func TestRefreshTeamSession(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, bob, _ := seedConsole(t, st)
	stampGen(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	n := 0
	newSID := func() string {
		n++
		return sid32('n', n)
	}
	refresh := func(old string) (string, bool) {
		t.Helper()
		s := newSID()
		u, ok, err := st.RefreshTeamSession(ctx, old, s, bob, 2, now)
		if err != nil {
			t.Fatalf("refresh %s: %v", old, err)
		}
		if ok && u.ID != bob {
			t.Fatalf("refresh answered user %d", u.ID)
		}
		return s, ok
	}
	live := func(s string) bool {
		return countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NULL`, s) == 1
	}
	params := platformstore.MemberChangeParams{TeamID: 2, UserID: bob, Actor: platformstore.Actor{UserID: ann}, Now: now,
		MirrorOwners: func(context.Context) ([]int64, error) { return []int64{ann}, nil }}
	toggle := func() {
		t.Helper()
		if _, err := st.RevokeMemberSessions(ctx, params, nil); err != nil {
			t.Fatal(err)
		}
	}
	old := "sbob0000000000000000000000000000"

	if _, ok := refresh(old); ok {
		t.Fatal("a live session was swapped")
	}
	toggle()
	if live(old) {
		t.Fatal("the toggle left the old session live")
	}
	s1, ok := refresh(old)
	if !ok || !live(s1) {
		t.Fatalf("toggle → refresh: ok=%v live=%v", ok, live(s1))
	}
	if countRows(t, st, `SELECT COUNT(*) FROM user_session n JOIN user_session o ON o.sid = ? WHERE n.sid = ? AND n.created_at = o.created_at`, old, s1) != 1 {
		t.Fatal("the swap moved the chain's age")
	}
	if _, ok := refresh(old); ok {
		t.Fatal("the old session was swapped twice")
	}
	if live(old) {
		t.Fatal("the swap revived the old session")
	}

	// Role both ways: each change ends the current session and it is swapped again.
	if _, err := st.SetMemberRole(ctx, params, "owner"); err != nil {
		t.Fatal(err)
	}
	s2, ok := refresh(s1)
	if !ok || live(s1) {
		t.Fatalf("member → owner: ok=%v old live=%v", ok, live(s1))
	}
	if _, err := st.SetMemberRole(ctx, params, "member"); err != nil {
		t.Fatal(err)
	}
	s3, ok := refresh(s2)
	if !ok {
		t.Fatal("owner → member: refused")
	}

	// A root bridged from a direct team session hangs on the new one after the swap.
	child := sid32('c', 1)
	if _, err := st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, parent_sid) VALUES (?, ?, NULL, 'root', ?)`,
		child, bob, s3); err != nil {
		t.Fatal(err)
	}
	toggle()
	s4, ok := refresh(s3)
	if !ok || countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND parent_sid = ?`, child, s4) != 1 {
		t.Fatalf("chain kept: ok=%v", ok)
	}

	// A bridged team session whose head ended is not swapped.
	if _, err := st.DB().Exec(`UPDATE user_session SET parent_sid = ? WHERE sid = ?`, child, s4); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE user_session SET parent_sid = NULL WHERE sid = ?`, child); err != nil {
		t.Fatal(err)
	}
	toggle()
	if _, err := st.DB().Exec(`UPDATE user_session SET revoked_at = UTC_TIMESTAMP(3) WHERE sid = ?`, child); err != nil {
		t.Fatal(err)
	}
	if _, ok := refresh(s4); ok {
		t.Fatal("swapped under an ended chain head")
	}
	if _, err := st.DB().Exec(`UPDATE user_session SET revoked_at = NULL WHERE sid = ?`, child); err != nil {
		t.Fatal(err)
	}
	s5, ok := refresh(s4)
	if !ok {
		t.Fatal("swap under a live head refused")
	}

	// Sign-out of the other devices after a toggle: no swap.
	toggle()
	if _, err := st.SignOutOtherDevices(ctx, bob, "sbob1000000000000000000000000000", platformstore.SessionLiveness{}, now); err != nil {
		t.Fatal(err)
	}
	if _, ok := refresh(s5); ok {
		t.Fatal("swapped after sign-out of the other devices")
	}

	// A password change after a toggle: no swap.
	s6 := sid32('p', 1)
	if _, err := st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen) SELECT ?, id, 2, 'team', credential_gen FROM platform_user WHERE id = ?`, s6, bob); err != nil {
		t.Fatal(err)
	}
	toggle()
	if _, err := st.ChangePassword(ctx, platformstore.PasswordChange{UserID: bob, Hash: "h2", KeepChain: "sbob1000000000000000000000000000",
		Verify: func(string, bool) error { return nil }, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, ok := refresh(s6); ok {
		t.Fatal("swapped after a password change")
	}

	// Removal after a toggle: no swap.
	s7 := sid32('r', 1)
	if _, err := st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen) SELECT ?, id, 2, 'team', credential_gen FROM platform_user WHERE id = ?`, s7, bob); err != nil {
		t.Fatal(err)
	}
	toggle()
	if _, err := st.RemoveMember(ctx, params); err != nil {
		t.Fatal(err)
	}
	if _, ok := refresh(s7); ok {
		t.Fatal("swapped after removal")
	}
	if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND team_id = 2 AND rights_revoked_at IS NOT NULL`, bob) != 0 {
		t.Fatal("removal left a rights mark")
	}
}

// stampGen gives the seeded sessions the generation createSessionTx records.
func stampGen(t *testing.T, st *platformstore.Store) {
	t.Helper()
	if _, err := st.DB().Exec(`UPDATE user_session s JOIN platform_user u ON u.id = s.user_id SET s.cred_gen = u.credential_gen WHERE s.cred_gen IS NULL`); err != nil {
		t.Fatal(err)
	}
}

func sid32(tag byte, n int) string {
	b := []byte("00000000000000000000000000000000")
	b[0] = tag
	b[31] = byte('0' + n%10)
	b[30] = byte('0' + n/10%10)
	return string(b)
}
