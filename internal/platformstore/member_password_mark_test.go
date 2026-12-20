package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// seedSetTeam is seedJoinLink (team 2 acme with a join link, its owner ann 101, the stranger 104
// new@x.io) plus team 5 alfa, active, with two owners (106 alf, 107 alg) and the stranger as its
// only other member: the team whose owner may set the stranger's password.
func seedSetTeam(t *testing.T, st *platformstore.Store) (now time.Time, token string) {
	t.Helper()
	_, _, now, _, token = seedJoinLink(t, st)
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, email_verified_at, status) VALUES
 (106, 'alf@x.io', 'alf', 'h', '2026-11-01', 'active'), (107, 'alg@x.io', 'alg', 'h', '2026-11-01', 'active')`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (5, 'alfa', 'Alfa', 'lk_t_alfa0001', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (5, 106, 'owner', 'active'), (5, 107, 'owner', 'active'),
 (5, 104, 'member', 'active')`,
	} {
		s23Exec(t, st, q)
	}
	return now, token
}

func setByAlfa(st *platformstore.Store, actor int64, hash string, at time.Time) (platformstore.MemberPasswordChange, error) {
	return st.SetMemberPassword(context.Background(), platformstore.MemberPasswordParams{
		TeamID: 5, UserID: 104, Actor: platformstore.Actor{UserID: actor}, Now: at,
		Hash: hash, From: "alf", Link: "https://alfa.example/", IP: "203.0.113.9",
	})
}

func resetByAlfa(st *platformstore.Store, tokenHash string, at time.Time) error {
	_, err := st.SendMemberReset(context.Background(), platformstore.MemberPasswordParams{
		TeamID: 5, UserID: 104, Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: 100, IP: "203.0.113.9",
		Letter: func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "reset", TokenHash: tokenHash, CodeHash: "c" + tokenHash[1:],
					ExpiresAt: at.Add(time.Hour)},
				platformstore.Letter{Template: "reset", Link: "https://beta.example/reset#token=x&team=alfa", Code: "123456"}, nil
		},
	})
	return err
}

func pendingRequest(t *testing.T, st *platformstore.Store, at time.Time) int64 {
	t.Helper()
	rows, err := st.PendingJoinRequests(context.Background(), 2, at)
	if err != nil || len(rows) != 1 {
		t.Fatalf("pending rows = %+v, %v", rows, err)
	}
	return rows[0].ID
}

func approveInAcme(st *platformstore.Store, requestID int64, at time.Time, stage func(context.Context, platformstore.JoinMember) error) (platformstore.JoinDecisionResult, error) {
	if stage == nil {
		stage = func(context.Context, platformstore.JoinMember) error { return nil }
	}
	return st.ApproveJoinRequest(context.Background(), platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: requestID, Actor: platformstore.Actor{UserID: 101}, Now: at,
		Permissions: []byte(`[]`), ApprovedLink: "https://acme.example/", Stage: stage,
		Enable: func(context.Context, platformstore.JoinMember) (bool, error) { return true, nil },
	})
}

// A password a team owner set marks the account: until a reset by letter or code it joins,
// creates and links nothing outside that team (hostile review of S2, finding 1); the set expires
// every reset letter already sent (finding 2); the «password changed» letter names no team
// (finding 3); the audit row is written with the change (finding 4).
func TestMemberPasswordMark(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, token := seedSetTeam(t, st)

	// The stranger asks to join acme; alfa's owner sends a reset letter, then sets the password.
	res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{
		TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper, Now: now.Add(time.Minute),
		RequestLink: "https://acme.example/workspace#people",
	})
	if err != nil || res.State != platformstore.JoinPending {
		t.Fatalf("join request = %+v, %v", res, err)
	}
	request := pendingRequest(t, st, now.Add(time.Minute))
	if err := resetByAlfa(st, hex64('a'), now.Add(2*time.Minute)); err != nil {
		t.Fatalf("reset letter: %v", err)
	}
	setAt := now.Add(3 * time.Minute)
	if _, err := setByAlfa(st, 106, "alfa-set-hash", setAt); err != nil {
		t.Fatalf("set: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team = 5 AND password_set_by = 106
 AND password_set_at = ?`, setAt); n != 1 {
		t.Fatalf("mark rows = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 104 AND purpose = 'reset' AND used_at IS NULL`); n != 0 {
		t.Fatalf("live reset letters after the set = %d", n)
	}
	if _, err := st.ResetByLink(ctx, hex64('a'), "taken-over-hash", now.Add(4*time.Minute)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("the letter sent before the set = %v, want ErrTokenInvalid", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'new@x.io' AND template = 'password_set' AND team_id IS NULL`); n != 1 {
		t.Fatalf("password_set letters without a team = %d", n)
	}
	for action, n := range map[string]int{"member_password_set": 1, "member_password_reset": 1} {
		if got := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = ? AND team_id = 5 AND actor_user_id = 106
 AND ip = '203.0.113.9' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.target_user')) = '104'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.handle')) = 'new-person'`, action); got != n {
			t.Fatalf("%s audits = %d, want %d", action, got, n)
		}
	}

	// Every way into another team, or to a team of its own, or to a Google sign-in: refused.
	marked := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, platformstore.ErrResetPasswordFirst) {
			t.Fatalf("%s while marked = %v, want ErrResetPasswordFirst", name, err)
		}
	}
	_, err = approveInAcme(st, request, now.Add(5*time.Minute), nil)
	marked("approve", err)
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE id = ? AND status = 'pending'`, request); n != 1 {
		t.Fatalf("refused approval changed the request: %d", n)
	}
	_, err = st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper, Now: now.Add(5 * time.Minute)})
	marked("join by link", err)
	s23Exec(t, st, `INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at) VALUES
 (2, 'new@x.io', 'member', '[]', ?, 101, '2099-01-01'), (2, 'new@x.io', 'member', '[]', ?, 101, '2099-01-01')`, hex64('i'), hex64('k'))
	_, err = st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(5 * time.Minute),
		PasswordMatches: func(string) bool { return true },
		Handoff:         platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}})
	marked("accept invite with the password", err)
	google := &platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-104", Email: "new@x.io",
		EmailVerified: true, EmailAuthoritative: true}
	_, err = st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('k'), Now: now.Add(5 * time.Minute),
		Provider: google, ProviderEmail: "new@x.io", UnusableHash: func() (string, error) { return "!unusable", nil },
		Handoff: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('l'), ExpiresAt: now.Add(time.Hour)}})
	marked("accept invite with Google", err)
	_, err = st.CreateTeam(ctx, newTeam(104, "mine", now.Add(5*time.Minute)))
	marked("create a team", err)
	marked("link Google", st.CompleteGoogleLink(ctx, 104, sid("xlink"), *google, now.Add(4*time.Minute), now.Add(5*time.Minute)))
	signUp, err := st.SignUp(ctx, platformstore.SignUpParams{Email: "new@x.io", PasswordHash: "typed", TeamName: "Mine", Slug: "mine2",
		HandleBase: "mine", Now: now.Add(5 * time.Minute), PendingTTL: time.Hour, MaxLettersPerHour: 100,
		PasswordMatches: func(string) bool { return true }, TermsVersion: "2026-11",
		Letter: func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{}, platformstore.Letter{}, errors.New("no letter for a marked account")
		}})
	if err != nil || signUp.Reason != "password_set_by_team" {
		t.Fatalf("sign-up with the set password = %+v, %v", signUp, err)
	}
	if n := countRows(t, st, `SELECT
 (SELECT COUNT(*) FROM team_member WHERE user_id = 104 AND team_id <> 5)
 + (SELECT COUNT(*) FROM team WHERE slug IN ('mine', 'mine2'))
 + (SELECT COUNT(*) FROM platform_identity WHERE user_id = 104)`); n != 0 {
		t.Fatalf("a refused path left %d rows", n)
	}

	// The person's own profile change keeps the mark: the owner knows the set password and could
	// make that change too.
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xroot"))
	if _, err := st.ChangePassword(ctx, platformstore.PasswordChange{UserID: 104, Hash: "own-hash", KeepChain: sid("xroot"),
		Live: s23Live(now), Verify: func(string, bool) error { return nil }, Now: now.Add(6 * time.Minute)}); err != nil {
		t.Fatalf("profile change: %v", err)
	}
	_, err = approveInAcme(st, request, now.Add(7*time.Minute), nil)
	marked("approve after a profile change", err)

	// The marking team itself is not «another team»: removed and invited back, the person joins.
	s23Exec(t, st, `UPDATE team_member SET status = 'removed' WHERE team_id = 5 AND user_id = 104`)
	s23Exec(t, st, `INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at) VALUES
 (5, 'new@x.io', 'member', '[]', ?, 106, '2099-01-01')`, hex64('m'))
	if _, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('m'), Now: now.Add(8 * time.Minute),
		PasswordMatches: func(string) bool { return true },
		Handoff:         platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('n'), ExpiresAt: now.Add(time.Hour)}}); err != nil {
		t.Fatalf("back into the marking team: %v", err)
	}
	s23Exec(t, st, `UPDATE team_member SET status = 'active' WHERE team_id = 5 AND user_id = 104`)

	// A reset by letter proves the inbox: the mark goes and the request can be approved.
	if err := resetByAlfa(st, hex64('b'), now.Add(9*time.Minute)); err != nil {
		t.Fatalf("second reset letter: %v", err)
	}
	if _, err := st.ResetByLink(ctx, hex64('b'), "owner-free-hash", now.Add(10*time.Minute)); err != nil {
		t.Fatalf("reset by link: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL AND password_set_by IS NULL
 AND password_set_at IS NULL`); n != 1 {
		t.Fatalf("mark left after the reset: %d", n)
	}
	approved, err := approveInAcme(st, request, now.Add(11*time.Minute), nil)
	if err != nil || approved.State != platformstore.JoinJoined {
		t.Fatalf("approve after the reset = %+v, %v", approved, err)
	}
	// And Google links, from a sign-in after the reset (the reset ended every session).
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xlink2"))
	if err := st.CompleteGoogleLink(ctx, 104, sid("xlink2"), *google, now.Add(12*time.Minute), now.Add(13*time.Minute)); err != nil {
		t.Fatalf("Google link after the reset: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = 104 AND provider = 'google'`); n != 1 {
		t.Fatalf("identity after the link = %d", n)
	}
}

// Every credential write but a sign-out expires the reset letters already sent (finding 2): the
// old link must not change the password again.
func TestCredentialWritesExpireResetLetters(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	live := func() int {
		return countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 104 AND purpose = 'reset' AND used_at IS NULL`)
	}
	plant := func(c byte) {
		s23Exec(t, st, `INSERT INTO email_token (user_id, purpose, token_hash, expires_at) VALUES (104, 'reset', ?, '2099-01-01')`, hex64(c))
	}

	// Sign out everywhere: a session matter, the letter stays (it still proves the inbox).
	plant('a')
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xroot"))
	if _, err := st.SignOutAccount(ctx, platformstore.AccountSignOut{UserID: 104, SID: sid("xroot"), Audience: "root"}, now); err != nil {
		t.Fatalf("sign out: %v", err)
	}
	if n := live(); n != 1 {
		t.Fatalf("live reset letters after a sign-out = %d, want 1", n)
	}
	// A reset by one letter expires the others.
	plant('b')
	if _, err := st.ResetByLink(ctx, hex64('a'), "first-reset-hash", now.Add(time.Minute)); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if n := live(); n != 0 {
		t.Fatalf("live reset letters after a reset = %d", n)
	}
	if _, err := st.ResetByLink(ctx, hex64('b'), "second-reset-hash", now.Add(2*time.Minute)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("the other letter = %v, want ErrTokenInvalid", err)
	}
	// The person's own profile change.
	plant('c')
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xroot2"))
	if _, err := st.ChangePassword(ctx, platformstore.PasswordChange{UserID: 104, Hash: "own-hash", KeepChain: sid("xroot2"),
		Live: s23Live(now), Verify: func(string, bool) error { return nil }, Now: now.Add(3 * time.Minute)}); err != nil {
		t.Fatalf("profile change: %v", err)
	}
	if n := live(); n != 0 {
		t.Fatalf("live reset letters after a profile change = %d", n)
	}
	// An owner's set.
	plant('d')
	if _, err := setByAlfa(st, 106, "alfa-set-hash", now.Add(4*time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	if n := live(); n != 0 {
		t.Fatalf("live reset letters after a set = %d", n)
	}
	// A pending sign-up an invite activates with the typed password.
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (108, 'half@x.io', 'half', 'h', 'pending')`)
	s23Exec(t, st, `INSERT INTO email_token (user_id, purpose, token_hash, expires_at) VALUES (108, 'reset', ?, '2099-01-01')`, hex64('e'))
	s23Exec(t, st, `INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at) VALUES
 (5, 'half@x.io', 'member', '[]', ?, 106, '2099-01-01')`, hex64('i'))
	if _, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(5 * time.Minute),
		NewPasswordHash: "invite-hash", Handoff: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}}); err != nil {
		t.Fatalf("accept as a pending account: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 108 AND purpose = 'reset' AND used_at IS NULL`); n != 0 {
		t.Fatalf("live reset letters after the invite set the password = %d", n)
	}
}

// The team's hourly cap on one member (finding 5) is kept in the control plane: it counts every
// owner of the team, and only this team's actions on this member.
func TestMemberPasswordPairCap(t *testing.T) {
	st := openFresh(t)
	now, _ := seedSetTeam(t, st)
	for i, actor := range []int64{106, 107, 106} {
		if _, err := setByAlfa(st, actor, "alfa-set-hash", now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}
	if _, err := setByAlfa(st, 107, "alfa-set-hash", now.Add(3*time.Minute)); !errors.Is(err, platformstore.ErrMemberPasswordCap) {
		t.Fatalf("fourth set in the hour = %v, want ErrMemberPasswordCap", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set'`); n != 3 {
		t.Fatalf("set audits = %d, want 3 (a refused set writes none)", n)
	}
	if _, err := setByAlfa(st, 107, "alfa-set-hash", now.Add(time.Hour+time.Second)); err != nil {
		t.Fatalf("set after the first left the window: %v", err)
	}
	// Letters are counted on their own.
	for i, c := range []byte{'a', 'b', 'c'} {
		if err := resetByAlfa(st, hex64(c), now.Add(time.Hour+time.Duration(i+2)*time.Minute)); err != nil {
			t.Fatalf("reset %d: %v", i, err)
		}
	}
	if err := resetByAlfa(st, hex64('d'), now.Add(time.Hour+6*time.Minute)); !errors.Is(err, platformstore.ErrMemberPasswordCap) {
		t.Fatalf("fourth reset in the hour = %v, want ErrMemberPasswordCap", err)
	}
}

// The race between an owner's set and another team's approval of the same person is settled by
// the account lock, in both orders (finding 1).
func TestMemberPasswordMarkRace(t *testing.T) {
	const blocked = 300 * time.Millisecond
	type result struct {
		err error
	}
	waitBlocked := func(t *testing.T, done <-chan result) {
		t.Helper()
		select {
		case r := <-done:
			t.Fatalf("finished without waiting for the account lock: %v", r.err)
		case <-time.After(blocked):
		}
	}

	// The set holds the account first: the approval waits, then reads the mark.
	t.Run("set first", func(t *testing.T) {
		st := openFresh(t)
		ctx := context.Background()
		now, token := seedSetTeam(t, st)
		if _, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper,
			Now: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		request := pendingRequest(t, st, now.Add(time.Minute))
		tx, err := st.DB().BeginTxx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT id FROM platform_user WHERE id = 104 FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		done := make(chan result, 1)
		go func() {
			_, err := approveInAcme(st, request, now.Add(2*time.Minute), nil)
			done <- result{err}
		}()
		waitBlocked(t, done)
		if _, err := tx.Exec(`UPDATE platform_user SET password_set_team = 5, password_set_by = 106, password_set_at = ? WHERE id = 104`,
			now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := <-done; !errors.Is(r.err, platformstore.ErrResetPasswordFirst) {
			t.Fatalf("approval after the set = %v, want ErrResetPasswordFirst", r.err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = 104`); n != 0 {
			t.Fatalf("acme memberships = %d", n)
		}
	})

	// The approval holds the account first and reserves the membership: the set waits, then sees
	// the other team.
	t.Run("approval first", func(t *testing.T) {
		st := openFresh(t)
		ctx := context.Background()
		now, _ := seedSetTeam(t, st)
		tx, err := st.DB().BeginTxx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`SELECT id FROM platform_user WHERE id = 104 FOR SHARE`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'member', 'joining')`); err != nil {
			t.Fatal(err)
		}
		done := make(chan result, 1)
		go func() {
			_, err := setByAlfa(st, 106, "alfa-set-hash", now.Add(time.Minute))
			done <- result{err}
		}()
		waitBlocked(t, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := <-done; !errors.Is(r.err, platformstore.ErrMemberElsewhere) {
			t.Fatalf("set after the approval = %v, want ErrMemberElsewhere", r.err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL AND password_hash = 'h'`); n != 1 {
			t.Fatalf("refused set changed the account: %d", n)
		}
	})

	// The real approval, stopped between its reservation and its staging: the set sees the
	// reservation, and the approval then finishes.
	t.Run("approval mid-way", func(t *testing.T) {
		st := openFresh(t)
		ctx := context.Background()
		now, token := seedSetTeam(t, st)
		if _, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper,
			Now: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		request := pendingRequest(t, st, now.Add(time.Minute))
		staging, release := make(chan struct{}), make(chan struct{})
		done := make(chan result, 1)
		go func() {
			_, err := approveInAcme(st, request, now.Add(2*time.Minute), func(context.Context, platformstore.JoinMember) error {
				close(staging)
				<-release
				return nil
			})
			done <- result{err}
		}()
		<-staging
		_, err := setByAlfa(st, 106, "alfa-set-hash", now.Add(2*time.Minute))
		close(release)
		if !errors.Is(err, platformstore.ErrMemberElsewhere) {
			t.Fatalf("set during the approval = %v, want ErrMemberElsewhere", err)
		}
		if r := <-done; r.err != nil {
			t.Fatalf("approval: %v", r.err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = 104 AND status = 'active'`); n != 1 {
			t.Fatalf("acme membership = %d", n)
		}
	})
}

// The old doors of team #1 that set someone else's password — the accounts screen's reset
// (ResetTeamOneByAdmin) and an account re-created over a linked handle (LinkTeamOneAdmin) — go
// through the same guarded set as the people screen (second hostile review of S2, finding 1):
// another team or an operator refused and nothing changes, the mark, the audit with the door, the
// letter, one hourly cap across every door. Setting one's own account is one's own change.
func TestTeamOneOldDoorsGuarded(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	if err := st.EnsureTeamOne(ctx, "grbpwr_test", []platformstore.TeamOneAdmin{
		{Username: "boss", PasswordHash: "h-boss", Super: true},
		{Username: "helper", PasswordHash: "h-helper"},
		{Username: "roamer", PasswordHash: "h-roamer"},
		{Username: "op", PasswordHash: "h-op"},
	}); err != nil {
		t.Fatal(err)
	}
	id := func(handle string) int64 {
		t.Helper()
		var v int64
		if err := st.DB().Get(&v, `SELECT id FROM platform_user WHERE handle = ?`, handle); err != nil {
			t.Fatal(err)
		}
		return v
	}
	boss, helper, roamer := id("boss"), id("helper"), id("roamer")
	now := time.Now().UTC().Truncate(time.Millisecond)
	by := func(via string) platformstore.TeamOneSet {
		return platformstore.TeamOneSet{ActorHandle: "boss", IP: "203.0.113.9", Via: via, Base: "beta.example"}
	}
	hashOf := func(uid int64) string {
		t.Helper()
		var h string
		if err := st.DB().Get(&h, `SELECT password_hash FROM platform_user WHERE id = ?`, uid); err != nil {
			t.Fatal(err)
		}
		return h
	}

	// Only in team #1: the reset goes through, marks the account by team #1 and the admin, writes the
	// audit with its door; no email, no letter.
	if _, err := st.ResetTeamOneByAdmin(ctx, "helper", "h-helper-1", by("accounts_reset"), now); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team = 1 AND password_set_by = ?`,
		helper, boss); n != 1 {
		t.Fatalf("mark after the old reset = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set' AND team_id = 1
 AND actor_user_id = ? AND ip = '203.0.113.9' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.via')) = 'accounts_reset'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.letter')) = 'false'`, boss); n != 1 {
		t.Fatalf("old reset audits = %d", n)
	}
	// With an email the letter goes, naming the admin and team #1, with team #1's sign-in link.
	s23Exec(t, st, `UPDATE platform_user SET email = 'helper@x.io', email_verified_at = ? WHERE id = ?`, now, helper)
	if _, err := st.LinkTeamOneAdmin(ctx, "helper", "h-helper-2", false, by("accounts_create"), now.Add(time.Minute)); err != nil {
		t.Fatalf("re-link: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'helper@x.io' AND template = 'password_set'
 AND team_id IS NULL AND JSON_UNQUOTE(JSON_EXTRACT(payload, '$.link')) = 'https://grbpwr.beta.example/'`); n != 1 {
		t.Fatalf("password_set letters of the re-link = %d", n)
	}
	// One cap across the doors: two sets so far, the people screen's door counts too.
	if _, err := st.ResetTeamOneByAdmin(ctx, "helper", "h-helper-3", by("accounts_reset"), now.Add(2*time.Minute)); err != nil {
		t.Fatalf("third set: %v", err)
	}
	if _, err := st.ResetTeamOneByAdmin(ctx, "helper", "h-helper-4", by("accounts_reset"), now.Add(3*time.Minute)); !errors.Is(err, platformstore.ErrMemberPasswordCap) {
		t.Fatalf("fourth set in the hour = %v, want ErrMemberPasswordCap", err)
	}
	if h := hashOf(helper); h != "h-helper-3" {
		t.Fatalf("hash after the capped set = %q", h)
	}

	// In another team (any state but removed): both doors refuse, nothing changes.
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status) VALUES (5, 'alfa', 'Alfa', 'lk_t_alfa0001', 'active')`)
	s23Exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES (5, ?, 'member', 'frozen')`, roamer)
	if _, err := st.ResetTeamOneByAdmin(ctx, "roamer", "h-evil", by("accounts_reset"), now); !errors.Is(err, platformstore.ErrMemberElsewhere) {
		t.Fatalf("old reset of a member of another team = %v", err)
	}
	if _, err := st.LinkTeamOneAdmin(ctx, "roamer", "h-evil", false, by("accounts_create"), now); !errors.Is(err, platformstore.ErrMemberElsewhere) {
		t.Fatalf("re-link of a member of another team = %v", err)
	}
	if _, err := st.LinkTeamOneAdmin(ctx, "roamer", "h-evil", true, platformstore.TeamOneSet{Via: "bootstrap"}, now); !errors.Is(err, platformstore.ErrMemberElsewhere) {
		t.Fatalf("bootstrap re-link of a member of another team = %v", err)
	}
	if h := hashOf(roamer); h != "h-roamer" {
		t.Fatalf("hash of the refused account = %q", h)
	}
	// A platform operator: refused.
	s23Exec(t, st, `UPDATE platform_user SET is_operator = 1 WHERE handle = 'op'`)
	if _, err := st.ResetTeamOneByAdmin(ctx, "op", "h-evil", by("accounts_reset"), now); !errors.Is(err, platformstore.ErrMemberElsewhere) {
		t.Fatalf("old reset of an operator = %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE password_set_team IS NOT NULL AND id <> ?`, helper); n != 0 {
		t.Fatalf("marks on refused accounts = %d", n)
	}

	// The bootstrap names no person: the mark and the audit have no actor.
	s23Exec(t, st, `DELETE FROM team_member WHERE team_id = 5`)
	if _, err := st.LinkTeamOneAdmin(ctx, "roamer", "h-roamer-2", true, platformstore.TeamOneSet{Via: "bootstrap"}, now); err != nil {
		t.Fatalf("bootstrap re-link: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team = 1 AND password_set_by IS NULL`, roamer); n != 1 {
		t.Fatalf("bootstrap mark = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set' AND team_id = 1
 AND actor_user_id IS NULL AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.via')) = 'bootstrap'`); n != 1 {
		t.Fatalf("bootstrap audits = %d", n)
	}

	// One's own account through the reset screen: one's own change, no mark, no cap row.
	if _, err := st.ResetTeamOneByAdmin(ctx, "boss", "h-boss-2", by("accounts_reset"), now); err != nil {
		t.Fatalf("own reset: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_hash = 'h-boss-2' AND password_set_team IS NULL`, boss); n != 1 {
		t.Fatalf("own reset rows = %d", n)
	}
}

// The marking team is deleted: the mark stays (the owners who knew the set password are still
// those people), and the person's own «forgot password» lifts it; then the person joins another
// team.
func TestMarkedAccountResetsAfterTeamDeleted(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, token := seedSetTeam(t, st)
	if _, err := setByAlfa(st, 106, "alfa-set-hash", now.Add(time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	if _, err := st.DeleteTeam(ctx, 5, now.Add(2*time.Minute), platformstore.DeleteRetention); err != nil {
		t.Fatalf("delete alfa: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team = 5`); n != 1 {
		t.Fatalf("mark after the team was deleted = %d rows", n)
	}
	join := func(at time.Time) (platformstore.JoinDecisionResult, error) {
		return st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper, Now: at,
			RequestLink: "https://acme.example/workspace#people"})
	}
	if _, err := join(now.Add(3 * time.Minute)); !errors.Is(err, platformstore.ErrResetPasswordFirst) {
		t.Fatalf("join while marked, team deleted = %v, want ErrResetPasswordFirst", err)
	}

	// The person's own «forgot password», as RequestPasswordReset sends it: no team, the public cap.
	sent, err := st.RequestPasswordReset(ctx, "new@x.io", now.Add(4*time.Minute), 3,
		func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "reset", TokenHash: hex64('q'), CodeHash: "c" + hex64('q')[1:],
					ExpiresAt: now.Add(time.Hour)},
				platformstore.Letter{Template: "reset", Link: "https://beta.example/reset#token=x", Code: "123456"}, nil
		})
	if err != nil || !sent {
		t.Fatalf("own reset letter = %v, %v", sent, err)
	}
	if _, err := st.ResetByLink(ctx, hex64('q'), "own-hash", now.Add(5*time.Minute)); err != nil {
		t.Fatalf("own reset: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL`); n != 1 {
		t.Fatalf("mark left after the own reset: %d", n)
	}
	res, err := join(now.Add(6 * time.Minute))
	if err != nil || res.State != platformstore.JoinPending {
		t.Fatalf("join after the reset = %+v, %v", res, err)
	}
	approved, err := approveInAcme(st, pendingRequest(t, st, now.Add(6*time.Minute)), now.Add(7*time.Minute), nil)
	if err != nil || approved.State != platformstore.JoinJoined {
		t.Fatalf("approve after the reset = %+v, %v", approved, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = 104 AND status = 'active'`); n != 1 {
		t.Fatalf("acme memberships = %d", n)
	}
}

// An account with no email (every team #1 account) may have its password set by its team's owner
// and is marked as anyone; it has no letter to lift the mark (its own profile change does:
// TestOwnChangeLiftsMarkWithoutEmail). It joins no other team either way: the join link and the
// approval of a request it made before need a confirmed address, and an invite names an address,
// never this account — marked or not (the S2 decision on emailless accounts rests on this test).
func TestEmaillessAccountJoinsNoOtherTeam(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, token := seedSetTeam(t, st)
	// A request to join acme, made while the account still had its address.
	asked, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper, Now: now,
		RequestLink: "https://acme.example/workspace#people"})
	if err != nil || asked.State != platformstore.JoinPending {
		t.Fatalf("join request with the address = %+v, %v", asked, err)
	}
	request := pendingRequest(t, st, now)
	s23Exec(t, st, `UPDATE platform_user SET email = NULL WHERE id = 104`) // email_verified_at stays: the address alone
	s23Exec(t, st, `INSERT INTO platform_identity (user_id, provider, subject, email) VALUES (104, 'google', 'g-104', 'gone@x.io')`)

	tries := func(state string, at time.Time, inviteA, inviteB byte) {
		t.Helper()
		if _, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: 104, Token: token, Pepper: joinPepper, Now: at,
			RequestLink: "https://acme.example/workspace#people"}); !errors.Is(err, platformstore.ErrJoinConfirmEmail) {
			t.Fatalf("%s: join by link = %v, want ErrJoinConfirmEmail", state, err)
		}
		// The owner approves the request made with the address: refused, the request stays pending.
		if _, err := approveInAcme(st, request, at, nil); !errors.Is(err, platformstore.ErrJoinConfirmEmail) {
			t.Fatalf("%s: approve the request = %v, want ErrJoinConfirmEmail", state, err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE id = ? AND status = 'pending'`, request); n != 1 {
			t.Fatalf("%s: the refused approval changed the request: %d", state, n)
		}
		s23Exec(t, st, `INSERT INTO team_invite (team_id, email, role, permissions, token_hash, invited_by, expires_at) VALUES
 (2, 'gone@x.io', 'member', '[]', ?, 101, '2099-01-01'), (2, 'gone@x.io', 'member', '[]', ?, 101, '2099-01-01')`, hex64(inviteA), hex64(inviteB))
		// With the account's password: the address has no account, so this is a new person's
		// invite (terms first), never the emailless account.
		if _, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64(inviteA), Now: at,
			PasswordMatches: func(string) bool { return true }, NewPasswordHash: "typed", HandleBase: "gone",
			Handoff: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: at.Add(time.Hour)}}); !errors.Is(err, platformstore.ErrTermsRequired) {
			t.Fatalf("%s: accept invite with the password = %v, want ErrTermsRequired", state, err)
		}
		// With the account's own Google sign-in: the identity is another account's than the address's.
		if _, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64(inviteB), Now: at,
			Provider: &platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-104", Email: "gone@x.io",
				EmailVerified: true, EmailAuthoritative: true},
			ProviderEmail: "gone@x.io", UnusableHash: func() (string, error) { return "!unusable", nil },
			Handoff: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('l'), ExpiresAt: at.Add(time.Hour)}}); !errors.Is(err, platformstore.ErrInviteMismatch) {
			t.Fatalf("%s: accept invite with Google = %v, want ErrInviteMismatch", state, err)
		}
		if n := countRows(t, st, `SELECT
 (SELECT COUNT(*) FROM team_member WHERE user_id = 104 AND team_id <> 5)
 + (SELECT COUNT(*) FROM team_join_request WHERE user_id = 104 AND id <> ?)
 + (SELECT COUNT(*) FROM platform_user WHERE email = 'gone@x.io')`, request); n != 0 {
			t.Fatalf("%s: a refused path left %d rows", state, n)
		}
	}
	tries("not marked", now.Add(time.Minute), 's', 't')

	// The owner sets the password: allowed, no letter (no address), the mark as for anyone.
	letters := countRows(t, st, `SELECT COUNT(*) FROM platform_email`)
	if _, err := setByAlfa(st, 106, "alfa-set-hash", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("set without an email: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_hash = 'alfa-set-hash'
 AND password_set_team = 5 AND password_set_by = 106`); n != 1 {
		t.Fatalf("set and mark rows = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email`); n != letters {
		t.Fatalf("letters after a set without an email = %d, want %d", n, letters)
	}
	tries("marked", now.Add(3*time.Minute), 'u', 'v')
}

// An account with no email has no letter to reset by: its own profile change of the password it has
// lifts a team owner's mark in the same transaction and ends every other device, asked or not (the
// orchestrator's decision of 19.12). With an email the same change keeps the mark (only a reset by
// letter lifts it); a refused check changes nothing; a set (no password the person can type, no
// current one to check) lifts nothing. The lift keeps the set's trail (password_set_by / _at), and
// the trail keeps Google closed: the owner who knew the set password may have made the change, and
// an identity linked now would outlive the next set (the orchestrator's decision of 19.12).
func TestOwnChangeLiftsMarkWithoutEmail(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	// Well-formed hashes: passwords the person can type (passwordSet).
	pw := func(n int) string { return fmt.Sprintf("PBKDF2$sha256$1000$c2FsdA==$a2V5%d", n) }
	if _, err := setByAlfa(st, 106, pw(1), now.Add(time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root'), (?, 104, NULL, 'root')`,
		sid("xmine"), sid("xother"))
	change := func(hash string, signOutOthers bool, verify error, at time.Time) (platformstore.PasswordChanged, error) {
		return st.ChangePassword(ctx, platformstore.PasswordChange{UserID: 104, Hash: hash, KeepChain: sid("xmine"),
			SignOutOthers: signOutOthers, Live: s23Live(now), Verify: func(string, bool) error { return verify }, Now: at})
	}
	marked := func() bool {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team = 5 AND password_set_by = 106
 AND password_set_at IS NOT NULL`) == 1
	}
	revoked := func(name string) bool {
		return countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NOT NULL`, sid(name)) == 1
	}
	hashIs := func(h string) bool {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_hash = ?`, h) == 1
	}

	// With an email: the change goes through, the mark stays, no other device ends unasked.
	res, err := change(pw(2), false, nil, now.Add(2*time.Minute))
	if err != nil || res.Unmarked || len(res.SIDs) != 0 {
		t.Fatalf("change with an email = %+v, %v", res, err)
	}
	if !marked() || revoked("xother") {
		t.Fatalf("change with an email: marked %v, other device ended %v", marked(), revoked("xother"))
	}

	// Without an email: a refused check changes nothing.
	s23Exec(t, st, `UPDATE platform_user SET email = NULL WHERE id = 104`)
	if _, err := change(pw(3), false, errors.New("wrong current password"), now.Add(3*time.Minute)); !errors.Is(err, platformstore.ErrPasswordMismatch) {
		t.Fatalf("refused check = %v, want ErrPasswordMismatch", err)
	}
	if !marked() || !hashIs(pw(2)) || revoked("xother") {
		t.Fatalf("a refused check changed: marked %v, hash kept %v, other device ended %v", marked(), hashIs(pw(2)), revoked("xother"))
	}

	// A set over a password the person cannot type (no current one to check): the mark stays.
	s23Exec(t, st, `UPDATE platform_user SET password_hash = '!unusable' WHERE id = 104`)
	res, err = change(pw(4), false, nil, now.Add(4*time.Minute))
	if err != nil || res.Unmarked || !marked() || revoked("xother") {
		t.Fatalf("set without a password = %+v, %v; marked %v, other device ended %v", res, err, marked(), revoked("xother"))
	}

	// The person's own change of the password it has: the mark goes in the same commit and every
	// other device ends though the request did not ask.
	res, err = change(pw(5), false, nil, now.Add(5*time.Minute))
	if err != nil || !res.Unmarked || len(res.SIDs) != 1 || res.SIDs[0] != sid("xother") {
		t.Fatalf("own change without an email = %+v, %v", res, err)
	}
	trail := func() bool {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL AND password_set_by = 106
 AND password_set_at IS NOT NULL`) == 1
	}
	if !trail() || !hashIs(pw(5)) {
		t.Fatalf("after the own change: trail %v, hash %v", trail(), hashIs(pw(5)))
	}
	if !revoked("xother") || revoked("xmine") {
		t.Fatalf("own change: other device ended %v, this one ended %v", revoked("xother"), revoked("xmine"))
	}
	// Google from the device that changed it, the flow started after the change: refused, nothing written.
	google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-104", Email: "own.104@gmail.com",
		EmailVerified: true, EmailAuthoritative: true}
	noLink := func(name, session string, started time.Time) {
		t.Helper()
		if err := st.CompleteGoogleLink(ctx, 104, sid(session), google, started, started.Add(10*time.Second)); !errors.Is(err, platformstore.ErrResetPasswordFirst) {
			t.Fatalf("Google link %s = %v, want ErrResetPasswordFirst", name, err)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = 104`); n != 0 {
			t.Fatalf("identities after the refused link %s = %d", name, n)
		}
	}
	noLink("after the lift", "xmine", now.Add(5*time.Minute+30*time.Second))
	// Nothing left to lift; the trail stays.
	if res, err := change(pw(6), false, nil, now.Add(6*time.Minute)); err != nil || res.Unmarked || !trail() {
		t.Fatalf("second change = %+v, %v; trail %v", res, err, trail())
	}
	noLink("after a second change", "xmine", now.Add(6*time.Minute+30*time.Second))

	// The owner sets it again and the person lifts it again from a new sign-in: still no Google.
	if _, err := setByAlfa(st, 106, pw(7), now.Add(7*time.Minute)); err != nil {
		t.Fatalf("second set: %v", err)
	}
	if !marked() {
		t.Fatal("the second set left no mark")
	}
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xmine2"))
	res, err = st.ChangePassword(ctx, platformstore.PasswordChange{UserID: 104, Hash: pw(8), KeepChain: sid("xmine2"),
		Live: s23Live(now), Verify: func(string, bool) error { return nil }, Now: now.Add(8 * time.Minute)})
	if err != nil || !res.Unmarked || !trail() {
		t.Fatalf("own change after the second set = %+v, %v; trail %v", res, err, trail())
	}
	noLink("after the second lift", "xmine2", now.Add(8*time.Minute+30*time.Second))

	// Unmarked, it creates a team of its own from the session it changed the password on.
	own := newTeam(104, "mine", now.Add(9*time.Minute))
	own.RootSID = sid("xmine2")
	if _, err := st.CreateTeam(ctx, own); err != nil {
		t.Fatalf("own team after the change: %v", err)
	}
}

// An account with no email whose password no team owner ever set links Google as before.
func TestEmaillessLinksGoogleWithoutTrail(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	s23Exec(t, st, `UPDATE platform_user SET email = NULL WHERE id = 104`)
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL AND password_set_at IS NULL`); n != 1 {
		t.Fatalf("seeded account is not trail-free: %d", n)
	}
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("xfree"))
	google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-104", Email: "own.104@gmail.com",
		EmailVerified: true, EmailAuthoritative: true}
	if err := st.CompleteGoogleLink(ctx, 104, sid("xfree"), google, now.Add(time.Minute), now.Add(2*time.Minute)); err != nil {
		t.Fatalf("Google link without a trail: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = 104 AND provider = 'google' AND subject = 'g-104'`); n != 1 {
		t.Fatalf("identity after the link = %d", n)
	}
}
