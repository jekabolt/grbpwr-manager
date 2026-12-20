package platformstore_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// waitLockWaiters waits until n lock requests on table are WAITING.
func waitLockWaiters(t *testing.T, st *platformstore.Store, table string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for countRows(t, st, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = ? AND LOCK_STATUS = 'WAITING'`, table) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d lock requests never waited on %s", n, table)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func recv(t *testing.T, name string, c chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("%s did not finish", name)
		return nil
	}
}

// An invite's second step and a press of the team's join link by the same person: the press holds
// the account and asks for the team's live invites, so the accept must not hold the invite while it
// waits for the account (team → account → invite → membership; accounts-flow S2, Codex pass 7 № 1).
// The reservation is gone between the steps (a sweep or a removal), so the press reaches the invites.
func TestAcceptInviteAndJoinTakeOneLockOrder(t *testing.T) {
	ctx := context.Background()
	st := openFresh(t)
	st.DB().SetMaxOpenConns(8)
	_, stranger, now, _, token := seedJoinLink(t, st)
	s1Invite(t, st, 2, "new@x.io", 'i', now)
	at := now.Add(time.Minute)

	joinDone, acceptDone, staged := make(chan error, 1), make(chan error, 1), make(chan struct{})
	var commit func() error
	stage := func(context.Context, platformstore.Invite, string) error {
		defer close(staged)
		if _, err := st.DB().Exec(`DELETE FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'joining'`, stranger); err != nil {
			t.Error(err)
			return err
		}
		holder, err := st.DB().Beginx()
		if err != nil {
			t.Error(err)
			return err
		}
		var id int64
		if err := holder.Get(&id, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, stranger); err != nil {
			t.Error(err)
			return err
		}
		commit = holder.Commit
		go func() {
			_, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: stranger, Token: token,
				Pepper: joinPepper, Now: at})
			joinDone <- err
		}()
		waitLockWaiters(t, st, "platform_user", 1)
		return nil
	}
	go func() {
		_, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('i'), Now: at,
			PasswordMatches: func(string) bool { return true },
			Handoff:         platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: at.Add(time.Hour)},
			Stage:           stage})
		acceptDone <- err
	}()
	<-staged
	if commit == nil {
		t.Fatal("the stage did not hold the account")
	}
	// The accept's second step waits for the account too, behind the press.
	waitLockWaiters(t, st, "platform_user", 2)
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	errJoin, errAccept := recv(t, "join", joinDone), recv(t, "accept", acceptDone)
	// Both end with their own answer: the press, with the invite it found, or refused when the accept
	// took that invite first; the accept, or refused when the press did. The person ends a member.
	if errJoin != nil && !errors.Is(errJoin, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("join = %v, want its own answer, not a deadlock", errJoin)
	}
	if errAccept != nil && !errors.Is(errAccept, platformstore.ErrTokenInvalid) {
		t.Fatalf("accept = %v, want its own answer, not a deadlock", errAccept)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`, stranger); n != 1 {
		t.Fatalf("join = %v, accept = %v: the person is not a member", errJoin, errAccept)
	}
	if n := st.DeadlockVictims(); n != 0 {
		t.Fatalf("%d deadlock victims, want none", n)
	}
}

// An approve and a role change of the same person: the role change holds the person's account and
// asks for the owners' rows, so the approve must not hold the acting owner's row while it waits for
// the account (Codex pass 7 № 2).
func TestApproveAndRoleChangeTakeOneLockOrder(t *testing.T) {
	ctx := context.Background()
	st := openFresh(t)
	owner, stranger, now, _, token := seedJoinLink(t, st)
	if _, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: stranger, Token: token,
		Pepper: joinPepper, Now: now}); err != nil {
		t.Fatal(err)
	}
	req := pendingRequest(t, st, now)
	at := now.Add(time.Minute)
	errRole, errApprove := bothBehindAccount(t, st, stranger, false, func() error {
		_, err := st.SetMemberRole(ctx, platformstore.MemberChangeParams{TeamID: 2, UserID: stranger,
			Actor: platformstore.Actor{UserID: owner}, Now: at}, "owner")
		return err
	}, func() error {
		_, err := st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{TeamID: 2, RequestID: req,
			Actor: platformstore.Actor{UserID: owner}, Now: at, Role: "member", ApprovedLink: "https://acme.example/",
			Stage:  func(context.Context, platformstore.JoinMember) error { return nil },
			Enable: func(context.Context, platformstore.JoinMember) (bool, error) { return true, nil }})
		return err
	})
	if errApprove != nil {
		t.Fatalf("approve = %v", errApprove)
	}
	if errRole == nil || isDeadlock(errRole) || errors.Is(errRole, platformstore.ErrTryAgain) {
		t.Fatalf("role change of a person not yet a member = %v, want its own refusal", errRole)
	}
	if n := st.DeadlockVictims(); n != 0 {
		t.Fatalf("%d deadlock victims, want none", n)
	}
}

// Two people, each an owner of both teams, set each other's password at once, one in each team:
// each holds its team's two member rows and reads the other's rows of the other team (Codex pass 7
// № 3). The cycle stays, so it is forced: the victim is run again, and both end with their own
// answer (the person is in another team), neither with a deadlock or «try again».
func TestCrossingPasswordSetsRetryTheDeadlockVictim(t *testing.T) {
	ctx := context.Background()
	st := openFresh(t)
	st.DB().SetMaxOpenConns(8)
	now, _ := seedSetTeam(t, st)
	for _, q := range []string{
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (6, 'bravo', 'Bravo', 'lk_t_bravo001', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (6, 106, 'owner', 'active'), (6, 107, 'owner', 'active')`,
	} {
		s23Exec(t, st, q)
	}
	var arrived atomic.Int32
	gate := make(chan struct{})
	defer st.SetMemberRowsLockedHook(func(int64) {
		// The first attempt of each waits for the other's, so both hold their rows before either reads on.
		n := arrived.Add(1)
		if n == 2 {
			close(gate)
		}
		if n <= 2 {
			<-gate
		}
	})()
	at := now.Add(time.Minute)
	set := func(team, actor, target int64) chan error {
		c := make(chan error, 1)
		go func() {
			_, err := st.SetMemberPassword(ctx, platformstore.MemberPasswordParams{TeamID: team, UserID: target,
				Actor: platformstore.Actor{UserID: actor}, Now: at, Hash: tpw(int(team)), From: "x",
				Link: "https://alfa.example/", IP: "203.0.113.9"})
			c <- err
		}()
		return c
	}
	d1, d2 := set(5, 106, 107), set(6, 107, 106)
	e1, e2 := recv(t, "set in alfa", d1), recv(t, "set in bravo", d2)
	for _, e := range []error{e1, e2} {
		if !errors.Is(e, platformstore.ErrMemberElsewhere) {
			t.Fatalf("sets = %v, %v: both want «in another team»", e1, e2)
		}
	}
	if n := st.DeadlockVictims(); n != 1 {
		t.Fatalf("%d deadlock victims, want the one forced", n)
	}
}
