package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

const joinPepper = "join-link-test-pepper-32-bytes-long"

func seedJoinLink(t *testing.T, st *platformstore.Store) (owner, stranger int64, now time.Time, link platformstore.TeamJoinLink, token string) {
	t.Helper()
	owner, _, _ = seedConsole(t, st)
	stranger = 104
	now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	if _, err := st.DB().Exec(`UPDATE platform_user SET email_verified_at = ? WHERE id IN (101,102)`, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO platform_user
(id, email, handle, password_hash, email_verified_at, status) VALUES
(104, 'new@x.io', 'new-person', 'h', ?, 'active')`, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var err error
	// Turned on two hours earlier: the turn-on stays out of the rotation cap's hour.
	link, err = st.SetJoinLinkEnabled(context.Background(), platformstore.JoinLinkChange{
		TeamID: 2, Actor: platformstore.Actor{UserID: owner}, IP: "2001:db8::1", Now: now.Add(-2 * time.Hour),
	}, true)
	if err != nil || link.Gen != 1 {
		t.Fatal(err)
	}
	token = platformstore.JoinLinkToken(joinPepper, link.TeamID, link.Gen, link.Nonce)
	return owner, stranger, now, link, token
}

func TestJoinLinkTokenAndRequestRef(t *testing.T) {
	nonce := []byte("0123456789abcdef")
	a := platformstore.JoinLinkToken(joinPepper, 42, 7, nonce)
	b := platformstore.JoinLinkToken(joinPepper, 42, 7, nonce)
	if len(a) != 22 || a != b || !platformstore.JoinLinkMatches(joinPepper, 42, 7, nonce, a) {
		t.Fatalf("token %q %q", a, b)
	}
	if platformstore.JoinLinkMatches(joinPepper, 42, 8, nonce, a) ||
		platformstore.JoinLinkMatches(joinPepper, 42, 7, []byte("fedcba9876543210"), a) {
		t.Fatal("join token survived a generation or nonce change")
	}
	if a := platformstore.JoinRequestRef(joinPepper, 9); len(a) != 22 || a == platformstore.JoinRequestRef(joinPepper, 10) {
		t.Fatalf("request refs %q %q", a, platformstore.JoinRequestRef(joinPepper, 10))
	}
}

func TestJoinLinkEnsureRotateAndCaps(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	owner, stranger, now, first, token := seedJoinLink(t, st)
	again, on, err := st.JoinLinkState(ctx, platformstore.JoinLinkChange{
		TeamID: 2, Actor: platformstore.Actor{UserID: owner}, IP: "10.0.0.1", Now: now.Add(time.Minute),
	})
	if err != nil || !on || again.Gen != first.Gen || string(again.Nonce) != string(first.Nonce) {
		t.Fatalf("second copy = %+v, %v", again, err)
	}
	res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{
		TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, IP: "10.0.0.2", Now: now.Add(2 * time.Minute),
		RequestLink: "https://acme.example/workspace#people",
	})
	if err != nil || res.State != platformstore.JoinPending {
		t.Fatalf("pending request = %+v, %v", res, err)
	}
	rotated, err := st.RotateJoinLink(ctx, platformstore.JoinLinkChange{
		TeamID: 2, Actor: platformstore.Actor{UserID: owner}, IP: "10.0.0.1", Now: now.Add(3 * time.Minute),
	})
	if err != nil || rotated.Gen != 2 || string(rotated.Nonce) == string(first.Nonce) {
		t.Fatalf("rotate = %+v, %v", rotated, err)
	}
	if _, err := st.JoinLinkInfo(ctx, 2, token, joinPepper); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("old token: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE team_id = 2 AND status = 'closed'`); n != 1 {
		t.Fatalf("closed requests = %d", n)
	}
	for i := 2; i <= 10; i++ {
		_, err := st.RotateJoinLink(ctx, platformstore.JoinLinkChange{
			TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(time.Duration(i+2) * time.Minute),
		})
		if err != nil {
			t.Fatalf("rotation %d: %v", i, err)
		}
	}
	if _, err := st.RotateJoinLink(ctx, platformstore.JoinLinkChange{
		TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(20 * time.Minute),
	}); !errors.Is(err, platformstore.ErrRotateCap) {
		t.Fatalf("eleventh rotation: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action = 'join_link_copy'`); n != 1 {
		t.Fatalf("copy audits = %d", n)
	}
}

func TestJoinLinkUsesNewestLiveInvite(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	owner, stranger, now, _, token := seedJoinLink(t, st)
	if _, err := st.DB().Exec(`INSERT INTO team_join_request
(team_id, user_id, gen, status, created_at) VALUES (2, ?, 1, 'pending', ?)`, stranger, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO team_invite
(team_id, email, role, permissions, token_hash, invited_by, expires_at, created_at) VALUES
(2, 'new@x.io', 'member', '[{"section":"orders","access":"read"}]', ?, ?, ?, ?),
(2, 'new@x.io', 'owner', '[]', ?, ?, ?, ?)`,
		hex64('a'), owner, now.Add(time.Hour), now.Add(-time.Minute), hex64('b'), owner, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	var staged, enabled platformstore.JoinMember
	res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{
		TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, IP: "10.2.3.4", Now: now.Add(time.Minute),
		Stage:  func(_ context.Context, m platformstore.JoinMember) error { staged = m; return nil },
		Enable: func(_ context.Context, m platformstore.JoinMember) (bool, error) { enabled = m; return true, nil },
	})
	if err != nil || res.State != platformstore.JoinJoined || res.EnablePending {
		t.Fatalf("join = %+v, %v", res, err)
	}
	if staged.InviteID == 0 || staged.Role != "owner" || enabled.InviteID != staged.InviteID {
		t.Fatalf("staged %+v enabled %+v", staged, enabled)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NOT NULL`, staged.InviteID); n != 1 {
		t.Fatalf("accepted newest invite = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE team_id = 2 AND accepted_at IS NULL`); n != 1 {
		t.Fatalf("older invite changed, live = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE team_id = 2 AND user_id = ? AND status = 'closed'`, stranger); n != 1 {
		t.Fatalf("stale join requests closed = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'join_by_link' AND ip = '10.2.3.4'`); n != 1 {
		t.Fatalf("join_by_link audits = %d", n)
	}
}

func TestJoinRequestCaps(t *testing.T) {
	t.Run("team queue", func(t *testing.T) {
		st := openFresh(t)
		_, stranger, now, _, token := seedJoinLink(t, st)
		for i := 0; i < 50; i++ {
			if _, err := st.DB().Exec(`INSERT INTO platform_user
(id, email, handle, password_hash, email_verified_at, status) VALUES (?, ?, ?, 'h', ?, 'active')`,
				200+i, fmt.Sprintf("queue-%d@x.io", i), fmt.Sprintf("queue-%d", i), now); err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB().Exec(`INSERT INTO team_join_request
(team_id, user_id, gen, status, created_at) VALUES (2, ?, 1, 'pending', ?)`, 200+i, now); err != nil {
				t.Fatal(err)
			}
		}
		_, err := st.JoinTeam(context.Background(), platformstore.JoinDecisionParams{
			TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, Now: now.Add(time.Minute),
		})
		if !errors.Is(err, platformstore.ErrJoinQueueFull) {
			t.Fatalf("full queue: %v", err)
		}
	})

	t.Run("team hour", func(t *testing.T) {
		st := openFresh(t)
		_, stranger, now, _, token := seedJoinLink(t, st)
		for i := 0; i < 20; i++ {
			if _, err := st.DB().Exec(`INSERT INTO team_join_request
(team_id, user_id, gen, status, created_at) VALUES (2, ?, 1, 'closed', ?)`, stranger, now); err != nil {
				t.Fatal(err)
			}
		}
		_, err := st.JoinTeam(context.Background(), platformstore.JoinDecisionParams{
			TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, Now: now.Add(time.Minute),
		})
		if !errors.Is(err, platformstore.ErrJoinRateLimited) {
			t.Fatalf("team hour: %v", err)
		}
	})

	t.Run("user open", func(t *testing.T) {
		st := openFresh(t)
		_, stranger, now, _, token := seedJoinLink(t, st)
		for i := 0; i < 5; i++ {
			if _, err := st.DB().Exec(`INSERT INTO team_join_request
(team_id, user_id, gen, status, created_at) VALUES (?, ?, 1, 'pending', ?)`, 10+i, stranger, now); err != nil {
				t.Fatal(err)
			}
		}
		_, err := st.JoinTeam(context.Background(), platformstore.JoinDecisionParams{
			TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, Now: now.Add(time.Minute),
		})
		if !errors.Is(err, platformstore.ErrJoinRateLimited) {
			t.Fatalf("user open: %v", err)
		}
	})
}

func TestJoinRequestDeclineCooldownAndApproveResume(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	owner, stranger, now, link, token := seedJoinLink(t, st)
	request := func(at time.Time) platformstore.PendingJoinRequest {
		t.Helper()
		res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{
			TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, IP: "10.0.0.9", Now: at,
			RequestLink: "https://acme.example/workspace#people",
		})
		if err != nil || res.State != platformstore.JoinPending {
			t.Fatalf("request = %+v, %v", res, err)
		}
		rows, err := st.PendingJoinRequests(ctx, 2, at)
		if err != nil || len(rows) != 1 {
			t.Fatalf("pending rows = %+v, %v", rows, err)
		}
		return rows[0]
	}
	first := request(now.Add(time.Minute))
	if err := st.DeclineJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: first.ID, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{
		TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, Now: now.Add(6 * 24 * time.Hour),
	})
	if err != nil || res.State != platformstore.JoinPending || countRows(t, st, `SELECT COUNT(*) FROM team_join_request`) != 1 {
		t.Fatalf("cooldown request = %+v, %v", res, err)
	}
	second := request(now.Add(8 * 24 * time.Hour))
	stageErr := errors.New("team database down")
	_, err = st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: second.ID, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(8*24*time.Hour + time.Minute),
		Permissions: []byte(`[{"section":"orders","access":"write"}]`), ApprovedLink: "https://acme.example/",
		Stage: func(context.Context, platformstore.JoinMember) error { return stageErr },
	})
	if !errors.Is(err, stageErr) {
		t.Fatalf("stage failure: %v", err)
	}
	if _, err := st.RotateJoinLink(ctx, platformstore.JoinLinkChange{
		TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(8*24*time.Hour + 2*time.Minute),
	}); err != nil {
		t.Fatalf("rotate after approval: %v", err)
	}
	if n, err := st.SweepJoining(ctx, now.Add(30*24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("approved reservation swept: %d, %v", n, err)
	}
	var staged platformstore.JoinMember
	approved, err := st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: second.ID, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(30*24*time.Hour + time.Minute),
		Permissions: []byte(`[{"section":"orders","access":"write"}]`), ApprovedLink: "https://acme.example/",
		Stage:  func(_ context.Context, m platformstore.JoinMember) error { staged = m; return nil },
		Enable: func(context.Context, platformstore.JoinMember) (bool, error) { return true, nil },
	})
	if err != nil || approved.State != platformstore.JoinJoined || staged.Gen != link.Gen {
		t.Fatalf("approve retry = %+v staged %+v, %v", approved, staged, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active' AND role = 'member'`, stranger); n != 1 || staged.Role != "member" {
		t.Fatalf("an approved request is a member: membership = %d, staged role %q", n, staged.Role)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE template = 'join_approved' AND to_email = 'new@x.io'`); n != 1 {
		t.Fatalf("join approved letters = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'join_approve'`); n != 1 {
		t.Fatalf("join approve audits = %d", n)
	}
}

func TestJoinSignUpAndConfirmCode(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, now, _, token := seedJoinLink(t, st)
	email := "code@x.io"
	makeLetter := func(userID int64, team *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
		if team == nil || team.ID != 2 {
			return platformstore.NewToken{}, platformstore.Letter{}, fmt.Errorf("wrong team: %+v", team)
		}
		return platformstore.NewToken{Purpose: "verify_join", TokenHash: hex64('c'), CodeHash: fmt.Sprintf("code-%d", userID),
			ExpiresAt: now.Add(time.Hour)}, platformstore.Letter{Template: "join_code", Link: "https://acme.example/join", Code: "123456", TeamID: 2}, nil
	}
	res, err := st.JoinSignUp(ctx, platformstore.JoinSignUpParams{
		TeamID: 2, Link: token, Pepper: joinPepper, Email: email, PasswordHash: "hash", HandleBase: "code",
		TermsVersion: "2026-11", Now: now, MaxLettersPerHour: 3, PasswordMatches: func(string) bool { return false },
		Letter: makeLetter,
	})
	if err != nil || !res.Created || res.TeamID != 2 {
		t.Fatalf("join signup = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE created_by = ?`, res.UserID); n != 0 {
		t.Fatalf("join signup created %d teams", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'verify_join' AND team_id IS NULL`, res.UserID); n != 1 {
		t.Fatalf("teamless join tokens = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = ? AND template = 'join_code' AND team_id = 2`, email); n != 1 {
		t.Fatalf("attributed join letters = %d", n)
	}
	// No Purpose: the store names the letter it checks (the service never sets it).
	attempt := platformstore.CodeAttempt{Email: email, Now: now.Add(time.Minute), AttemptKey: strings.Repeat("a", 64),
		Policy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 10, BlockFor: time.Hour},
		Match:  func(uid int64, stored string) bool { return uid == res.UserID && stored == fmt.Sprintf("code-%d", uid) },
	}
	// The inbox owner typing the code with another password cannot activate the sign-up.
	if _, err := st.ConfirmJoinCode(ctx, platformstore.ConfirmJoinParams{
		Attempt: attempt, TeamID: 2, Now: now.Add(time.Minute), RequestLink: "https://acme.example/workspace#people",
		PasswordMatches: func(string) bool { return false },
	}); !errors.Is(err, platformstore.ErrWrongPassword) {
		t.Fatalf("confirm with a wrong password: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'pending'`, res.UserID); n != 1 {
		t.Fatalf("wrong password activated the account: %d", n)
	}
	confirmed, err := st.ConfirmJoinCode(ctx, platformstore.ConfirmJoinParams{
		Attempt: attempt, TeamID: 2, Now: now.Add(time.Minute), RequestLink: "https://acme.example/workspace#people",
		PasswordMatches: func(stored string) bool { return stored == "hash" },
	})
	if err != nil || confirmed.State != platformstore.JoinPending {
		t.Fatalf("confirm = %+v, %v", confirmed, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_join_intent WHERE user_id = ?`, res.UserID); n != 0 {
		t.Fatalf("join intents = %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE user_id = ? AND status = 'pending'`, res.UserID); n != 1 {
		t.Fatalf("pending requests = %d", n)
	}
}

// The link is off until an admin turns it on: a team with no row, and a row from before the column
// (enabled 0), answer like an unknown link and copy nothing.
func TestJoinLinkOffByDefault(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	owner, _, _ := seedConsole(t, st)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	link, on, err := st.JoinLinkState(ctx, platformstore.JoinLinkChange{TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now})
	if err != nil || on || link.Gen != 0 {
		t.Fatalf("state with no row = %+v %v %v", link, on, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_link`); n != 0 {
		t.Fatalf("a read made %d link rows", n)
	}
	nonce := []byte("0123456789abcdef")
	if _, err := st.DB().Exec(`INSERT INTO team_join_link (team_id, gen, nonce, rotated_at, rotated_by) VALUES (2, 3, ?, ?, ?)`,
		nonce, now, owner); err != nil {
		t.Fatal(err)
	}
	old := platformstore.JoinLinkToken(joinPepper, 2, 3, nonce)
	if _, err := st.JoinLinkInfo(ctx, 2, old, joinPepper); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("an old row answered: %v", err)
	}
	if _, on, err := st.JoinLinkState(ctx, platformstore.JoinLinkChange{TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now}); err != nil || on {
		t.Fatalf("old row state on=%v %v", on, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'join_link_copy'`); n != 0 {
		t.Fatalf("copy audits = %d", n)
	}
	// Turning an old row on moves past every generation handed out before.
	got, err := st.SetJoinLinkEnabled(ctx, platformstore.JoinLinkChange{TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now}, true)
	if err != nil || got.Gen != 4 {
		t.Fatalf("turn on = %+v, %v", got, err)
	}
	if _, err := st.JoinLinkInfo(ctx, 2, old, joinPepper); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("the old link came back: %v", err)
	}
}

// Off: the page, joins and new requests stop, rotation is refused; requests already in are still
// listed, approved and declined. On again: a new link, the old one stays dead, pending requests move.
func TestJoinLinkOffAndOn(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	owner, stranger, now, first, token := seedJoinLink(t, st)
	if _, err := st.DB().Exec(`INSERT INTO platform_user
(id, email, handle, password_hash, email_verified_at, status) VALUES
(105, 'second@x.io', 'second-person', 'h', ?, 'active'),
(106, 'third@x.io', 'third-person', 'h', ?, 'active'),
(107, 'late@x.io', 'late-person', 'h', ?, 'active')`, now.Add(-time.Hour), now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	change := func(at time.Duration) platformstore.JoinLinkChange {
		return platformstore.JoinLinkChange{TeamID: 2, Actor: platformstore.Actor{UserID: owner}, Now: now.Add(at)}
	}
	join := func(user int64, tok string, at time.Duration) (platformstore.JoinDecisionResult, error) {
		return st.JoinTeam(ctx, platformstore.JoinDecisionParams{
			TeamID: 2, UserID: user, Token: tok, Pepper: joinPepper, IP: "10.0.0.2", Now: now.Add(at),
			RequestLink: "https://acme.example/workspace#people",
		})
	}
	for i, u := range []int64{stranger, 105, 106} {
		if res, err := join(u, token, time.Duration(i+1)*time.Minute); err != nil || res.State != platformstore.JoinPending {
			t.Fatalf("request %d = %+v, %v", u, res, err)
		}
	}
	reqID := func(user int64) int64 {
		var id int64
		if err := st.DB().Get(&id, `SELECT id FROM team_join_request WHERE team_id = 2 AND user_id = ?`, user); err != nil {
			t.Fatal(err)
		}
		return id
	}

	if _, err := st.SetJoinLinkEnabled(ctx, change(10*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetJoinLinkEnabled(ctx, change(11*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action = 'join_link_disable'`); n != 1 {
		t.Fatalf("disable audits = %d (a second off changes nothing)", n)
	}
	if _, err := st.JoinLinkInfo(ctx, 2, token, joinPepper); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("off link page: %v", err)
	}
	if _, err := join(107, token, 12*time.Minute); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("join on an off link: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE user_id = 107`); n != 0 {
		t.Fatal("an off link took a request")
	}
	if _, err := st.RotateJoinLink(ctx, change(13*time.Minute)); !errors.Is(err, platformstore.ErrJoinLinkOff) {
		t.Fatalf("rotate an off link: %v", err)
	}
	if l, on, err := st.JoinLinkState(ctx, change(14*time.Minute)); err != nil || on || l.Gen != 0 {
		t.Fatalf("off state = %+v %v %v", l, on, err)
	}
	pending, err := st.PendingJoinRequests(ctx, 2, now.Add(15*time.Minute))
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending while off = %d, %v", len(pending), err)
	}
	res, err := st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: reqID(stranger), Actor: platformstore.Actor{UserID: owner}, Now: now.Add(16 * time.Minute),
		ApprovedLink: "https://acme.example/",
	})
	if err != nil || res.State != platformstore.JoinJoined {
		t.Fatalf("approve while off = %+v, %v", res, err)
	}
	if err := st.DeclineJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: reqID(105), Actor: platformstore.Actor{UserID: owner}, Now: now.Add(17 * time.Minute),
	}); err != nil {
		t.Fatalf("decline while off: %v", err)
	}

	on, err := st.SetJoinLinkEnabled(ctx, change(20*time.Minute), true)
	if err != nil || on.Gen != first.Gen+1 || string(on.Nonce) == string(first.Nonce) {
		t.Fatalf("turn on = %+v, %v", on, err)
	}
	if _, err := st.JoinLinkInfo(ctx, 2, token, joinPepper); !errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		t.Fatalf("the old link came back: %v", err)
	}
	fresh := platformstore.JoinLinkToken(joinPepper, on.TeamID, on.Gen, on.Nonce)
	if name, err := st.JoinLinkInfo(ctx, 2, fresh, joinPepper); err != nil || name == "" {
		t.Fatalf("new link page = %q, %v", name, err)
	}
	if l, isOn, err := st.JoinLinkState(ctx, change(21*time.Minute)); err != nil || !isOn || l.Gen != on.Gen {
		t.Fatalf("on state = %+v %v %v", l, isOn, err)
	}
	again, err := st.SetJoinLinkEnabled(ctx, change(22*time.Minute), true)
	if err != nil || again.Gen != on.Gen || string(again.Nonce) != string(on.Nonce) {
		t.Fatalf("a second on = %+v, %v (must keep the link)", again, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_join_request WHERE user_id = 106 AND status = 'pending' AND gen = ?`, on.Gen); n != 1 {
		t.Fatal("the pending request did not move to the new link")
	}
	res, err = st.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: 2, RequestID: reqID(106), Actor: platformstore.Actor{UserID: owner}, Now: now.Add(23 * time.Minute),
		ApprovedLink: "https://acme.example/",
	})
	if err != nil || res.State != platformstore.JoinJoined {
		t.Fatalf("approve after on = %+v, %v", res, err)
	}
	if res, err := join(107, fresh, 24*time.Minute); err != nil || res.State != platformstore.JoinPending {
		t.Fatalf("join on the new link = %+v, %v", res, err)
	}
}
