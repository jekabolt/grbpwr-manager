package platformstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// A sign-in opening a team session while an owner removes the member or changes their role: both
// take team → account → membership, so neither holds the membership row while it waits for the
// account; both end, no deadlock victim, and the removal never leaves the new session live.
func TestTeamSessionAndMemberChangeTakeOneLockOrder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	open := func(st *platformstore.Store, sid string) func() error {
		return func() error { _, err := st.CreateTeamSession(ctx, sid, 102, 2, 0, now); return err }
	}
	change := func(st *platformstore.Store, role string) func() error {
		p := platformstore.MemberChangeParams{TeamID: 2, UserID: 102, Actor: platformstore.Actor{UserID: 101}, Now: now}
		return func() error {
			if role == "" {
				_, err := st.RemoveMember(ctx, p)
				return err
			}
			_, err := st.SetMemberRole(ctx, p, role)
			return err
		}
	}
	for _, c := range []struct {
		name         string
		role         string
		sessionFirst bool
	}{
		{"remove after a sign-in", "", true},
		{"sign-in after a remove", "", false},
		{"role after a sign-in", "owner", true},
		{"sign-in after a role", "owner", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := openFresh(t)
			seedConsole(t, st)
			first, second := open(st, "slockorder0000000000000000000000"), change(st, c.role)
			if !c.sessionFirst {
				first, second = second, first
			}
			e1, e2 := bothBehindAccount(t, st, 102, false, first, second)
			if e1 != nil || e2 != nil {
				t.Fatalf("calls = %v, %v", e1, e2)
			}
			if n := st.DeadlockVictims(); n != 0 {
				t.Fatalf("deadlock victims = %d", n)
			}
			// a change after the sign-in revoked the new session; a removal before it let none open;
			// a sign-in after a role change opens one with the new role
			want := 0
			if c.role != "" && !c.sessionFirst {
				want = 1
			}
			if n := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = 'slockorder0000000000000000000000' AND revoked_at IS NULL`); n != want {
				t.Fatalf("live new sessions = %d, want %d", n, want)
			}
		})
	}
}
