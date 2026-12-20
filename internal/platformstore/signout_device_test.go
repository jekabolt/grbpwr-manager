package platformstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// Log out ends this device only (accounts-flow S3): two devices × two teams.

func s3SID(name string) string { return name + strings.Repeat("0", 32-len(name)) }

const (
	s3User, s3Other  = 851, 852
	s3TeamA, s3TeamB = 85, 86
)

// seedS3Devices: s3User is a member of two teams and signed in on two devices, each a root session
// with a team session in each team handed off from it, plus a phone (a team session opened on its
// own). Each device root has an unused hand-off code. s3Other owns team A and has its own device.
func seedS3Devices(t *testing.T, st *platformstore.Store, now time.Time) {
	t.Helper()
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES
 (?, 's3-anna@x.io', 's3-anna', 'hash', 'active'), (?, 's3-boris@x.io', 's3-boris', 'hash', 'active')`, s3User, s3Other)
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status) VALUES
 (?, 's3-alpha', 'Alpha', 'lkb_t_s3alpha', 'active'), (?, 's3-beta', 'Beta', 'lkb_t_s3beta', 'active')`, s3TeamA, s3TeamB)
	s23Exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES
 (?, ?, 'owner', 'active'), (?, ?, 'owner', 'active'), (?, ?, 'owner', 'active')`,
		s3TeamA, s3User, s3TeamB, s3User, s3TeamA, s3Other)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, parent_sid, created_at, last_seen_at) VALUES
 (?, ?, NULL, 'root', NULL, ?, ?), (?, ?, ?, 'team', ?, ?, ?), (?, ?, ?, 'team', ?, ?, ?),
 (?, ?, NULL, 'root', NULL, ?, ?), (?, ?, ?, 'team', ?, ?, ?), (?, ?, ?, 'team', ?, ?, ?),
 (?, ?, ?, 'team', NULL, ?, ?),
 (?, ?, ?, 'team', NULL, ?, ?)`,
		s3SID("rootA"), s3User, now, now,
		s3SID("a1"), s3User, s3TeamA, s3SID("rootA"), now, now,
		s3SID("a2"), s3User, s3TeamB, s3SID("rootA"), now, now,
		s3SID("rootB"), s3User, now, now,
		s3SID("b1"), s3User, s3TeamA, s3SID("rootB"), now, now,
		s3SID("b2"), s3User, s3TeamB, s3SID("rootB"), now, now,
		s3SID("phone"), s3User, s3TeamB, now, now,
		s3SID("boris"), s3Other, s3TeamA, now, now)
	s23Exec(t, st, `INSERT INTO email_token (user_id, team_id, purpose, token_hash, expires_at, parent_sid) VALUES
 (?, ?, 'handoff', ?, ?, ?), (?, ?, 'handoff', ?, ?, ?), (?, NULL, 'signin', ?, ?, ?)`,
		s3User, s3TeamB, strings.Repeat("1", 64), now.Add(time.Minute), s3SID("rootA"),
		s3User, s3TeamB, strings.Repeat("2", 64), now.Add(time.Minute), s3SID("rootB"),
		s3User, strings.Repeat("3", 64), now.Add(time.Minute), s3SID("rootB"))
}

func s3Live(t *testing.T, st *platformstore.Store, names ...string) int {
	t.Helper()
	n := 0
	for _, name := range names {
		n += countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NULL`, s3SID(name))
	}
	return n
}

func s3OpenCodes(t *testing.T, st *platformstore.Store, root string) int {
	t.Helper()
	return countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE parent_sid = ? AND used_at IS NULL`, s3SID(root))
}

func s3Team(name string, team int64) platformstore.AccountSignOut {
	return platformstore.AccountSignOut{UserID: s3User, SID: s3SID(name), TeamID: team, Audience: platformstore.SessionTeam}
}

func s3Gen(t *testing.T, st *platformstore.Store) int {
	t.Helper()
	return countRows(t, st, `SELECT credential_gen FROM platform_user WHERE id = ?`, s3User)
}

func TestSignOutDeviceEndsOnlyThisDevice(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seedS3Devices(t, st, now)
	// A Google connect in flight on each device, started from a team session.
	if _, err := st.DB().Exec(`INSERT INTO oauth_link_ticket (ticket_hash, user_id, sid, expires_at) VALUES
 (REPEAT('8', 64), ?, ?, ?), (REPEAT('9', 64), ?, ?, ?)`,
		s3User, s3SID("a2"), now.Add(time.Minute), s3User, s3SID("b1"), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	openConnect := func(name string) int {
		return countRows(t, st, `SELECT COUNT(*) FROM oauth_link_ticket WHERE sid = ? AND used_at IS NULL`, s3SID(name))
	}

	// Log out from team A on device A: the whole device ends — its root, both teams, its code, its
	// connect in flight. Device B (its connect too), the phone and boris stay; no credential
	// generation change.
	out, err := st.SignOutDevice(ctx, s3Team("a1", s3TeamA), now.Add(time.Second))
	if err != nil || !out.Valid || len(out.SIDs) != 3 {
		t.Fatalf("device A log out = %+v, %v", out, err)
	}
	if s3Live(t, st, "rootA", "a1", "a2") != 0 {
		t.Fatal("device A still signed in somewhere")
	}
	if s3Live(t, st, "rootB", "b1", "b2", "phone", "boris") != 5 {
		t.Fatal("device A's log out ended another device")
	}
	if s3OpenCodes(t, st, "rootA") != 0 || s3OpenCodes(t, st, "rootB") != 2 {
		t.Fatal("log out expired the wrong codes")
	}
	if openConnect("a2") != 0 || openConnect("b1") != 1 {
		t.Fatalf("after device A's log out: its connect open %d, device B's %d (want 0, 1)", openConnect("a2"), openConnect("b1"))
	}
	if g := s3Gen(t, st); g != 0 {
		t.Fatalf("log out moved credential_gen to %d", g)
	}

	// The same token again, or another session of the ended device: nothing.
	for _, p := range []platformstore.AccountSignOut{s3Team("a1", s3TeamA), s3Team("a2", s3TeamB),
		{UserID: s3User, SID: s3SID("rootA"), Audience: platformstore.SessionRoot}} {
		again, err := st.SignOutDevice(ctx, p, now.Add(2*time.Second))
		if err != nil || again.Valid {
			t.Fatalf("ended session %s signed out again = %+v, %v", p.SID, again, err)
		}
	}

	// The phone's team session is a device of its own: only it ends.
	if out, err := st.SignOutDevice(ctx, s3Team("phone", s3TeamB), now.Add(3*time.Second)); err != nil || !out.Valid || len(out.SIDs) != 1 {
		t.Fatalf("phone log out = %+v, %v", out, err)
	}
	if s3Live(t, st, "phone") != 0 || s3Live(t, st, "rootB", "b1", "b2") != 3 {
		t.Fatal("phone log out ended the wrong sessions")
	}

	// A root token ends its device: root B, both teams opened from it, its codes.
	out, err = st.SignOutDevice(ctx, platformstore.AccountSignOut{UserID: s3User, SID: s3SID("rootB"), Audience: platformstore.SessionRoot}, now.Add(4*time.Second))
	if err != nil || !out.Valid || len(out.SIDs) != 3 {
		t.Fatalf("root log out = %+v, %v", out, err)
	}
	if s3Live(t, st, "rootB", "b1", "b2") != 0 || s3OpenCodes(t, st, "rootB") != 0 || openConnect("b1") != 0 || s3Live(t, st, "boris") != 1 {
		t.Fatal("root log out left device B or ended boris")
	}
	if g := s3Gen(t, st); g != 0 {
		t.Fatalf("log outs moved credential_gen to %d", g)
	}
}

// The same refusals as the account sign-out: a token that no longer stands for a live session of an
// active account (and member) changes nothing.
func TestSignOutDeviceRefusesStaleTokens(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	seedS3Devices(t, st, now)
	for _, c := range []struct {
		name string
		p    platformstore.AccountSignOut
	}{
		{"team token without a team", platformstore.AccountSignOut{UserID: s3User, SID: s3SID("a1"), Audience: platformstore.SessionTeam}},
		{"root token naming a team", platformstore.AccountSignOut{UserID: s3User, SID: s3SID("rootA"), TeamID: s3TeamA, Audience: platformstore.SessionRoot}},
		{"wrong team", s3Team("a1", s3TeamB)},
		{"someone else's session", platformstore.AccountSignOut{UserID: s3Other, SID: s3SID("a1"), TeamID: s3TeamA, Audience: platformstore.SessionTeam}},
		{"root sid as a team token", s3Team("rootA", s3TeamA)},
		{"console without operator", platformstore.AccountSignOut{UserID: s3User, SID: s3SID("rootA"), Audience: platformstore.SessionConsole}},
		{"operator flag on a non-operator", platformstore.AccountSignOut{UserID: s3User, SID: s3SID("a1"), TeamID: s3TeamA, Audience: platformstore.SessionTeam, Operator: true}},
		{"no such account", platformstore.AccountSignOut{UserID: 999, SID: s3SID("a1"), TeamID: s3TeamA, Audience: platformstore.SessionTeam}},
	} {
		out, err := st.SignOutDevice(ctx, c.p, now.Add(time.Second))
		if err != nil || out.Valid {
			t.Fatalf("%s: %+v, %v", c.name, out, err)
		}
	}
	s23Exec(t, st, `UPDATE team_member SET status = 'removed' WHERE team_id = ? AND user_id = ?`, s3TeamA, s3User)
	if out, err := st.SignOutDevice(ctx, s3Team("a1", s3TeamA), now.Add(time.Second)); err != nil || out.Valid {
		t.Fatalf("removed member: %+v, %v", out, err)
	}
	s23Exec(t, st, `UPDATE team_member SET status = 'active' WHERE team_id = ? AND user_id = ?`, s3TeamA, s3User)
	s23Exec(t, st, `UPDATE platform_user SET status = 'disabled' WHERE id = ?`, s3User)
	if out, err := st.SignOutDevice(ctx, s3Team("a1", s3TeamA), now.Add(time.Second)); err != nil || out.Valid {
		t.Fatalf("disabled account: %+v, %v", out, err)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, s3User); got != 7 {
		t.Fatalf("refused log outs left %d live sessions, want 7", got)
	}
	if s3OpenCodes(t, st, "rootA") != 1 || s3OpenCodes(t, st, "rootB") != 2 {
		t.Fatal("a refused log out expired codes")
	}
}

// Leaving a team ends only the leaver's sessions in that team, on every device; the root sessions
// and the other team stay. The client's log out that follows, with the token the leave just ended,
// changes nothing.
func TestLeaveTeamEndsOnlyThatTeam(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	seedS3Devices(t, st, now)
	ch, err := st.RemoveMember(ctx, platformstore.MemberChangeParams{
		TeamID: s3TeamA, UserID: s3User, Actor: platformstore.Actor{UserID: s3User},
		MirrorOwners: platformstore.Mirror(s3User, s3Other), Now: now.Add(time.Second),
	})
	if err != nil || len(ch.RevokedSessions) != 2 {
		t.Fatalf("leave = %+v, %v", ch, err)
	}
	if s3Live(t, st, "a1", "b1") != 0 {
		t.Fatal("a session in the team left outlived the leave")
	}
	if s3Live(t, st, "rootA", "a2", "rootB", "b2", "phone", "boris") != 6 {
		t.Fatal("the leave ended a root, the other team or someone else")
	}
	if out, err := st.SignOutDevice(ctx, s3Team("a1", s3TeamA), now.Add(2*time.Second)); err != nil || out.Valid {
		t.Fatalf("log out with the left team's token = %+v, %v", out, err)
	}
	if s3Live(t, st, "rootA", "a2", "rootB", "b2", "phone") != 5 || s3OpenCodes(t, st, "rootA") != 1 {
		t.Fatal("the log out after the leave ended this device")
	}
	if g := s3Gen(t, st); g != 0 {
		t.Fatalf("leave moved credential_gen to %d", g)
	}
}
