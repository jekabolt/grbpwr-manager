package platformstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// bothBehindAccount lines two calls up behind one held account lock: a holder takes the account FOR
// UPDATE, first starts and waits for it, then second starts and waits for it too, then the holder
// commits. The account goes to first, which then needs what second took before reaching the
// account: with one lock order (team → account → membership) second took nothing first needs, and
// both end; with the account after a membership row or a request row, the two wait in a cycle and
// one of them dies as the deadlock victim. secondFree: second may also end without the account at
// all (it no longer locks it). An owner's action takes the team row FOR UPDATE first (the creator
// guard): behind a join's FOR SHARE on it, it waits there, before the account, which is the same
// order. Answers both calls' errors.
func bothBehindAccount(t *testing.T, st *platformstore.Store, userID int64, secondFree bool, first, second func() error) (error, error) {
	t.Helper()
	// The holder, both calls and the probe each need a connection at once.
	st.DB().SetMaxOpenConns(8)
	tx, err := st.DB().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	if err := tx.Get(&id, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, userID); err != nil {
		t.Fatal(err)
	}
	var e1, e2 error
	got2 := false
	waitAccount := func(n int, done1, done2 chan error) {
		deadline := time.Now().Add(10 * time.Second)
		for !got2 && countRows(t, st, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME IN ('platform_user', 'team') AND LOCK_STATUS = 'WAITING'`) < n {
			select {
			case err := <-done1:
				t.Fatalf("the first call did not wait for the account: %v", err)
			case err := <-done2:
				if !secondFree {
					t.Fatalf("the second call did not wait for the account: %v", err)
				}
				e2, got2 = err, true
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d calls never waited for the account", n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	d1, d2 := make(chan error, 1), make(chan error, 1)
	go func() { d1 <- first() }()
	waitAccount(1, d1, nil)
	go func() { d2 <- second() }()
	waitAccount(2, d1, d2)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	left := 2
	if got2 {
		left = 1
	}
	for i := 0; i < left; i++ {
		select {
		case e1 = <-d1:
		case e2 = <-d2:
		case <-time.After(15 * time.Second):
			t.Fatal("the calls did not finish after the lock")
		}
	}
	return e1, e2
}

// A member pressing their own team's join link while an owner sets their password, sends them a
// reset letter or changes their membership: the join holds the account and asks for the membership
// row; the owner's action must not hold that row while it waits for the account (accounts-flow S2,
// Codex pass 6 № 1). Same for a second press of a pending requester while an owner declines.
func TestJoinAndOwnerActionsTakeOneLockOrder(t *testing.T) {
	ctx := context.Background()

	alfaJoin := func(t *testing.T, st *platformstore.Store, now time.Time) func() error {
		t.Helper()
		link, err := st.SetJoinLinkEnabled(ctx, platformstore.JoinLinkChange{
			TeamID: 5, Actor: platformstore.Actor{UserID: 106}, IP: "2001:db8::1", Now: now.Add(-2 * time.Hour),
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		token := platformstore.JoinLinkToken(joinPepper, link.TeamID, link.Gen, link.Nonce)
		return func() error {
			res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 5, UserID: 104, Token: token,
				Pepper: joinPepper, Now: now.Add(time.Minute)})
			if err == nil && res.State != platformstore.JoinAlreadyMember {
				t.Errorf("a member's join = %v, want already a member", res.State)
			}
			return err
		}
	}

	for _, c := range []struct {
		name string
		act  func(st *platformstore.Store, at time.Time) error
	}{
		{"owner reset letter", func(st *platformstore.Store, at time.Time) error {
			_, err := st.SendMemberReset(ctx, platformstore.MemberPasswordParams{TeamID: 5, UserID: 104,
				Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: 100, IP: "203.0.113.9", Letter: resetLetter('r', at)})
			return err
		}},
		{"owner set", func(st *platformstore.Store, at time.Time) error {
			_, err := setByAlfa(st, 106, tpw(1), at)
			return err
		}},
		{"role change", func(st *platformstore.Store, at time.Time) error {
			_, err := st.SetMemberRole(ctx, platformstore.MemberChangeParams{TeamID: 5, UserID: 104,
				Actor: platformstore.Actor{UserID: 106}, Now: at}, "owner")
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := openFresh(t)
			now, _ := seedSetTeam(t, st)
			join := alfaJoin(t, st, now)
			at := now.Add(time.Minute)
			errJoin, errAct := bothBehindAccount(t, st, 104, false, join, func() error { return c.act(st, at) })
			if errJoin != nil || errAct != nil {
				t.Fatalf("join = %v, %s = %v: both must end", errJoin, c.name, errAct)
			}
		})
	}

	t.Run("approve", func(t *testing.T) {
		// Approve reads the request, then the person's account, then the request row FOR UPDATE: a
		// second press holds the account and asks for the request row.
		st := openFresh(t)
		owner, stranger, now, _, token := seedJoinLink(t, st)
		press := func(at time.Time) error {
			_, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: stranger, Token: token,
				Pepper: joinPepper, Now: at})
			return err
		}
		if err := press(now); err != nil {
			t.Fatal(err)
		}
		rows, err := st.PendingJoinRequests(ctx, 2, now)
		if err != nil || len(rows) != 1 {
			t.Fatalf("pending rows = %+v, %v", rows, err)
		}
		at := now.Add(time.Minute)
		errJoin, errApprove := bothBehindAccount(t, st, stranger, false, func() error { return press(at) }, func() error {
			_, err := st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{TeamID: 2, RequestID: rows[0].ID,
				Actor: platformstore.Actor{UserID: owner}, Now: at, ApprovedLink: "https://acme.example/",
				Stage:  func(context.Context, platformstore.JoinMember) error { return nil },
				Enable: func(context.Context, platformstore.JoinMember) (bool, error) { return true, nil }})
			return err
		})
		if errJoin != nil || errApprove != nil {
			t.Fatalf("second press = %v, approve = %v: both must end", errJoin, errApprove)
		}
	})

	t.Run("decline", func(t *testing.T) {
		st := openFresh(t)
		owner, stranger, now, _, token := seedJoinLink(t, st)
		press := func(at time.Time) error {
			_, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: stranger, Token: token,
				Pepper: joinPepper, Now: at})
			return err
		}
		if err := press(now); err != nil {
			t.Fatal(err)
		}
		rows, err := st.PendingJoinRequests(ctx, 2, now)
		if err != nil || len(rows) != 1 {
			t.Fatalf("pending rows = %+v, %v", rows, err)
		}
		at := now.Add(time.Minute)
		errJoin, errDecline := bothBehindAccount(t, st, stranger, true, func() error { return press(at) }, func() error {
			return st.DeclineJoinRequest(ctx, platformstore.JoinRequestDecisionParams{TeamID: 2, RequestID: rows[0].ID,
				Actor: platformstore.Actor{UserID: owner}, IP: "2001:db8::1", Now: at})
		})
		if errJoin != nil || errDecline != nil {
			t.Fatalf("second press = %v, decline = %v: both must end", errJoin, errDecline)
		}
	})

	t.Run("team #1 admin reset", func(t *testing.T) {
		// Team #1's old doors lock the account by handle: behind a role change, which takes the
		// account then the membership row, the reset must not hold that row while it waits.
		st := openFresh(t)
		ids := seedTeamOneChange(t, st)
		at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		errRole, errReset := bothBehindAccount(t, st, ids["plain"], false, func() error {
			_, err := st.SetMemberRole(ctx, platformstore.MemberChangeParams{TeamID: 1, UserID: ids["plain"],
				Actor: platformstore.Actor{UserID: ids["boss"]}, Now: at}, "owner")
			return err
		}, func() error {
			_, err := st.ResetTeamOneByAdmin(ctx, platformstore.AccountGuard{Handle: "plain", Actor: platformstore.Actor{UserID: ids["boss"]}}, tpw(1),
				platformstore.TeamOneSet{ActorHandle: "boss", IP: "203.0.113.7", Via: "accounts_reset", Base: "beta.example"}, at)
			return err
		})
		if errRole != nil || errReset != nil {
			t.Fatalf("role change = %v, team #1 reset = %v: both must end", errRole, errReset)
		}
	})

	t.Run("legacy account write and section rights", func(t *testing.T) {
		// The old accounts screen's guarded write and a section-rights change both take the team, then
		// the account, then membership rows: behind a held account and a role change, both end.
		st := openFresh(t)
		ids := seedTeamOneChange(t, st)
		at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		boss := platformstore.Actor{UserID: ids["boss"]}
		wrote := 0
		errGuard, errRole := bothBehindAccount(t, st, ids["plain"], false, func() error {
			return st.GuardAccountWrite(ctx, platformstore.AccountGuard{TeamID: 1, Handle: "plain", Actor: boss},
				func() error { wrote++; return nil })
		}, func() error {
			_, err := st.SetMemberRole(ctx, platformstore.MemberChangeParams{TeamID: 1, UserID: ids["plain"],
				Actor: boss, Now: at}, "owner")
			return err
		})
		if errGuard != nil || errRole != nil || wrote != 1 {
			t.Fatalf("guarded write = %v (ran %d), role change = %v: both must end, the write once", errGuard, wrote, errRole)
		}
		// A section-rights change (RevokeMemberSessions) waits for the person's account holding no
		// membership row: a password set on the same person holds the account and asks for them.
		st2 := openFresh(t)
		ids2 := seedTeamOneChange(t, st2)
		st2.DB().SetMaxOpenConns(8)
		holder, err := st2.DB().Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		var id int64
		if err := holder.Get(&id, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, ids2["plain"]); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := st2.RevokeMemberSessions(ctx, platformstore.MemberChangeParams{TeamID: 1, UserID: ids2["plain"],
				Actor: platformstore.Actor{UserID: ids2["boss"]}, Now: at}, nil)
			done <- err
		}()
		waitLockWaiters(t, st2, "platform_user", 1)
		if n := countRows(t, st2, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = 'team_member' AND LOCK_TYPE = 'RECORD'`); n != 0 {
			t.Fatalf("the rights change holds %d membership locks while it waits for the account", n)
		}
		if err := holder.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := recv(t, "rights change", done); err != nil {
			t.Fatalf("rights change: %v", err)
		}
	})

	t.Run("owners on each other", func(t *testing.T) {
		// Two owners setting each other's password at once: each locks the other's account, then both
		// membership rows in one statement, so neither holds a row the other waits for.
		st := openFresh(t)
		now, _ := seedSetTeam(t, st)
		at := now.Add(time.Minute)
		set := func(actor, target int64) func() error {
			return func() error {
				_, err := st.SetMemberPassword(ctx, platformstore.MemberPasswordParams{TeamID: 5, UserID: target,
					Actor: platformstore.Actor{UserID: actor}, Now: at, Hash: tpw(int(target)), From: "o",
					Link: "https://alfa.example/", IP: "203.0.113.9"})
				return err
			}
		}
		for i := 0; i < 10; i++ {
			d1, d2 := make(chan error, 1), make(chan error, 1)
			go func() { d1 <- set(106, 107)() }()
			go func() { d2 <- set(107, 106)() }()
			if e1, e2 := <-d1, <-d2; isDeadlock(e1) || isDeadlock(e2) {
				t.Fatalf("round %d: owners on each other deadlocked: %v, %v", i, e1, e2)
			}
		}
	})
}
