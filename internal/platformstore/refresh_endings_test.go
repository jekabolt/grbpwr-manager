package platformstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestRefreshTeamSessionEndings (D1, after the hostile pass): a rights change first, then any other
// ending — sign-out with that very token (this device or everywhere), a password change by a binary
// that knows no marks, a day gone by, the team or the account deleted (and the team restored) — and
// the token is never swapped. The last write of a role change ends and marks a live session again.
func TestRefreshTeamSessionEndings(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	type env struct {
		st       *platformstore.Store
		ann, bob int64
		params   platformstore.MemberChangeParams
	}
	setup := func(t *testing.T) env {
		st := openFresh(t)
		ann, bob, _ := seedConsole(t, st)
		stampGen(t, st)
		return env{st, ann, bob, platformstore.MemberChangeParams{TeamID: 2, UserID: bob, Actor: platformstore.Actor{UserID: ann}, Now: now,
			MirrorOwners: func(context.Context) ([]int64, error) { return []int64{ann}, nil }}}
	}
	n := 0
	// marked: a fresh team session of bob, ended by a toggle.
	marked := func(t *testing.T, e env) string {
		t.Helper()
		n++
		sid := sid32('e', n)
		if _, err := e.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen)
SELECT ?, id, 2, 'team', credential_gen FROM platform_user WHERE id = ?`, sid, e.bob); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.RevokeMemberSessions(ctx, e.params, nil); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	swaps := func(t *testing.T, e env, old string) bool {
		t.Helper()
		n++
		_, ok, err := e.st.RefreshTeamSession(ctx, old, sid32('w', n), e.bob, 2, now)
		if err != nil {
			t.Fatalf("refresh: %v", err)
		}
		return ok
	}
	exec := func(t *testing.T, e env, q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name string
		then func(t *testing.T, e env, sid string)
	}{
		{"sign-out of this device with the ended token", func(t *testing.T, e env, sid string) {
			if _, err := e.st.SignOutDevice(ctx, platformstore.AccountSignOut{UserID: e.bob, SID: sid, TeamID: 2, Audience: platformstore.SessionTeam}, now); err != nil {
				t.Fatal(err)
			}
		}},
		{"sign-out everywhere with the ended token", func(t *testing.T, e env, sid string) {
			if _, err := e.st.SignOutAccount(ctx, platformstore.AccountSignOut{UserID: e.bob, SID: sid, TeamID: 2, Audience: platformstore.SessionTeam}, now); err != nil {
				t.Fatal(err)
			}
		}},
		{"password change by a binary without marks", func(t *testing.T, e env, sid string) {
			exec(t, e, `UPDATE platform_user SET credential_gen = credential_gen + 1 WHERE id = ?`, e.bob)
		}},
		{"a mark older than a day", func(t *testing.T, e env, sid string) {
			exec(t, e, `UPDATE user_session SET rights_revoked_at = ? WHERE sid = ?`, now.Add(-platformstore.MarkTTL-time.Minute), sid)
		}},
		{"team deleted and restored", func(t *testing.T, e env, sid string) {
			if _, err := e.st.DeleteTeam(ctx, 2, now, time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, err := e.st.RestoreTeam(ctx, 2, now); err != nil {
				t.Fatal(err)
			}
		}},
		{"account deleted, restored by hand", func(t *testing.T, e env, sid string) {
			if _, err := e.st.DeleteAccount(ctx, deleteParams(e.bob, "bob", now)); err != nil {
				t.Fatal(err)
			}
			exec(t, e, `UPDATE platform_user SET status = 'active', deleted_at = NULL, purge_at = NULL WHERE id = ?`, e.bob)
			exec(t, e, `UPDATE team_member SET status = 'active' WHERE user_id = ? AND status = 'frozen'`, e.bob)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			sid := marked(t, e)
			c.then(t, e, sid)
			if swaps(t, e, sid) {
				t.Fatal("swapped")
			}
		})
	}

	t.Run("control: a toggle alone swaps", func(t *testing.T) {
		e := setup(t)
		if !swaps(t, e, marked(t, e)) {
			t.Fatal("refused")
		}
	})

	// A sections change's last write (after the row is back on) ends a session swapped in between.
	t.Run("sections change: the last write ends a session swapped in between", func(t *testing.T) {
		e := setup(t)
		sid := marked(t, e) // the toggle's stage + revoke
		n++
		swapped := sid32('s', n)
		if _, ok, err := e.st.RefreshTeamSession(ctx, sid, swapped, e.bob, 2, now); err != nil || !ok {
			t.Fatalf("swap in between: ok=%v err=%v", ok, err)
		}
		ch, err := e.st.RevokeRightsSessions(ctx, e.bob, 2, now)
		if err != nil || len(ch.RevokedSessions) != 1 || ch.RevokedSessions[0] != swapped {
			t.Fatalf("last write: %v %v", ch.RevokedSessions, err)
		}
		if countRows(t, e.st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NOT NULL AND rights_revoked_at IS NOT NULL`, swapped) != 1 {
			t.Fatal("the in-between session is not ended and marked")
		}
		if !swaps(t, e, swapped) {
			t.Fatal("the in-between session does not swap again")
		}
	})

	// A role change's last write (after the mirror) ends a session swapped in between, owner or not.
	t.Run("role change: the last write ends a session swapped in between", func(t *testing.T) {
		e := setup(t)
		sid := marked(t, e)
		if _, err := e.st.SetMemberRole(ctx, e.params, "owner"); err != nil {
			t.Fatal(err)
		}
		n++
		swapped := sid32('m', n)
		if _, ok, err := e.st.RefreshTeamSession(ctx, sid, swapped, e.bob, 2, now); err != nil || !ok {
			t.Fatalf("swap in between: ok=%v err=%v", ok, err)
		}
		ch, err := e.st.RevokeRightsSessions(ctx, e.bob, 2, now)
		if err != nil || len(ch.RevokedSessions) == 0 {
			t.Fatalf("last write: %v %v", ch.RevokedSessions, err)
		}
		if countRows(t, e.st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NOT NULL AND rights_revoked_at IS NOT NULL`, swapped) != 1 {
			t.Fatal("the in-between session is not ended and marked")
		}
		if !swaps(t, e, swapped) {
			t.Fatal("the in-between session does not swap again")
		}
		if _, err := e.st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 2, UserID: e.bob, Actor: e.params.Actor, Now: now,
			MirrorOwners: e.params.MirrorOwners}); err == nil {
			if ch, err := e.st.RevokeRightsSessions(ctx, e.bob, 2, now); err != nil || len(ch.RevokedSessions) != 0 {
				t.Fatalf("a removed member: %v %v", ch.RevokedSessions, err)
			}
		}
	})
}
