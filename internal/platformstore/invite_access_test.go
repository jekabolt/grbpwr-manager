package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// As MySQL's JSON column gives them back (keys in its order), so a staged value compares as text.
const (
	tasksWrite = `[{"access":"write","section":"tasks"}]`
	tasksRead  = `[{"access":"read","section":"tasks"}]`
	filesRead  = `[{"access":"read","section":"files"}]`
)

func accessInvite(t *testing.T, st *platformstore.Store, email, role, perms string, h byte, now time.Time) platformstore.TeamInvite {
	t.Helper()
	inv, err := st.UpsertInvite(context.Background(), platformstore.InviteParams{
		TeamID: 2, Email: email, Role: role, Permissions: []byte(perms), TokenHash: hex64(h), Name: "Dan Cole",
		ExpiresAt: now.Add(time.Hour), Actor: platformstore.Actor{UserID: 101}, Now: now, MaxPerHour: 10,
		Letter: platformstore.Letter{To: email, Template: "invite"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func setAccess(st *platformstore.Store, inviteID, actor int64, role, perms string, now time.Time) (platformstore.TeamInvite, error) {
	return st.SetInviteAccess(context.Background(), platformstore.InviteAccessParams{TeamID: 2, InviteID: inviteID, Role: role,
		Permissions: []byte(perms), Actor: platformstore.Actor{UserID: actor}, Now: now})
}

// stagings records each staging of the member's row and the enable, in order (safe across goroutines).
type stagings struct {
	mu  sync.Mutex
	log []string
	// during runs inside the staging (the accept commit holds the invite and the reservation).
	during func()
}

func (s *stagings) add(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, line)
}

func (s *stagings) steps() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprint(s.log)
}

func (s *stagings) params(p platformstore.AcceptParams) platformstore.AcceptParams {
	p.Stage = func(_ context.Context, team tenant.Team, inv platformstore.Invite, _ string) error {
		if team.ID != inv.TeamID {
			return fmt.Errorf("staged in team %d for an invite of team %d", team.ID, inv.TeamID)
		}
		s.add("stage " + inv.Role + " " + compact(inv.Permissions))
		if s.during != nil {
			s.during()
		}
		return nil
	}
	p.Enable = func(context.Context, platformstore.Invite, int64, string) (bool, error) {
		s.add("enable")
		return true, nil
	}
	return p
}

func compact(raw []byte) string { return strings.ReplaceAll(string(raw), " ", "") }

func membership(t *testing.T, st *platformstore.Store, email string) string {
	t.Helper()
	var role, state string
	err := st.DB().QueryRow(`SELECT m.role, m.status FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = 2 AND u.email = ?`, email).Scan(&role, &state)
	if err != nil {
		return "none"
	}
	return role + " " + state
}

// SetInviteAccess changes a pending invite's role and rights only: no letter, the link, expiry,
// sender and name stay; pending only; the owner's (operator's) only.
func TestSetInviteAccess(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	inv := accessInvite(t, st, "dan@x.io", "member", tasksWrite, 'd', now)
	letters := func() int {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE invite_id = ?`, inv.ID)
	}
	type row struct{ token, expires, sent, name, by string }
	read := func() row {
		var r row
		if err := st.DB().QueryRow(`SELECT token_hash, CAST(expires_at AS CHAR), CAST(created_at AS CHAR), name, CAST(invited_by AS CHAR)
FROM team_invite WHERE id = ?`, inv.ID).Scan(&r.token, &r.expires, &r.sent, &r.name, &r.by); err != nil {
			t.Fatal(err)
		}
		return r
	}
	before, sent := read(), letters()

	if _, err := setAccess(st, inv.ID, 102, "member", tasksRead, now); !errors.Is(err, platformstore.ErrNotOwner) {
		t.Fatalf("a member changing an invite = %v, want ErrNotOwner", err)
	}
	got, err := setAccess(st, inv.ID, 101, "owner", `[]`, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != "owner" || compact(got.Permissions) != `[]` || got.Email != "dan@x.io" || got.Name != "Dan Cole" {
		t.Fatalf("changed invite = %+v", got)
	}
	// An operator acts as an entered operator (Actor.Operator), not as a user outside the team.
	if _, err := setAccess(st, inv.ID, 103, "member", tasksRead, now); !errors.Is(err, platformstore.ErrNotOwner) {
		t.Fatalf("a non-member by id = %v, want ErrNotOwner", err)
	}
	if _, err := st.SetInviteAccess(context.Background(), platformstore.InviteAccessParams{TeamID: 2, InviteID: inv.ID, Role: "member",
		Permissions: []byte(tasksRead), Actor: platformstore.Actor{UserID: 103, Operator: true}, Now: now}); err != nil {
		t.Fatalf("operator = %v", err)
	}
	if after := read(); after != before {
		t.Fatalf("the change touched the link, expiry, sender or name: %+v → %+v", before, after)
	}
	if n := letters(); n != sent {
		t.Fatalf("the change queued a letter: %d → %d", sent, n)
	}
	open, err := st.OpenInvites(context.Background(), 2)
	if err != nil || len(open) != 1 || open[0].Role != "member" || compact(open[0].Permissions) != tasksRead {
		t.Fatalf("listed after the change: %+v %s %v", open, open[0].Permissions, err)
	}

	// Expired: refused (resend first); revoked or accepted: not pending.
	if _, err := setAccess(st, inv.ID, 101, "member", tasksWrite, now.Add(2*time.Hour)); !errors.Is(err, platformstore.ErrInviteExpired) {
		t.Fatalf("expired = %v, want ErrInviteExpired", err)
	}
	if err := st.RevokeInvite(context.Background(), 2, inv.ID, platformstore.Actor{UserID: 101}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := setAccess(st, inv.ID, 101, "member", tasksWrite, now); !errors.Is(err, platformstore.ErrInviteNotFound) {
		t.Fatalf("revoked = %v, want ErrInviteNotFound", err)
	}
	// Another team's invite id is not this team's.
	other := accessInvite(t, st, "eve@x.io", "member", tasksWrite, 'e', now)
	if _, err := st.SetInviteAccess(context.Background(), platformstore.InviteAccessParams{TeamID: 1, InviteID: other.ID, Role: "member",
		Permissions: []byte(tasksRead), Actor: platformstore.Actor{UserID: 103, Operator: true}, Now: now}); !errors.Is(err, platformstore.ErrInviteNotFound) {
		t.Fatalf("other team's invite = %v, want ErrInviteNotFound", err)
	}
}

// An access change committed between the accept's reservation and its accept commit (reserve →
// [change] → accept) is what the accept commit stages: an owner invite cut down to a member with read
// rights joins as that member, and the replaced access is never written.
func TestInviteAccessChangedAfterReserveIsStaged(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	inv := accessInvite(t, st, "dan@x.io", "owner", tasksWrite, 'd', now)
	defer st.SetAcceptReservedHook(func(int64) {
		if _, err := setAccess(st, inv.ID, 101, "member", tasksRead, now); err != nil {
			t.Errorf("change between the steps: %v", err)
		}
	})()
	rec := &stagings{}
	res, err := st.AcceptInvite(context.Background(), rec.params(platformstore.AcceptParams{TokenHash: hex64('d'), Now: now.Add(time.Minute),
		NewPasswordHash: "typed", Handle: "dan", TermsVersion: "v1",
		ProviderCode: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}}))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprint([]string{"stage member " + tasksRead, "enable"}); rec.steps() != want {
		t.Fatalf("steps = %s, want %s (the replaced owner access is never staged)", rec.steps(), want)
	}
	if !res.Created || res.EnablePending {
		t.Fatalf("result = %+v", res)
	}
	if m := membership(t, st, "dan@x.io"); m != "member active" {
		t.Fatalf("membership = %s, want member active (never the owner the change replaced)", m)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NOT NULL`, inv.ID); n != 1 {
		t.Fatal("invite not consumed")
	}
	// After the accept commit the invite is no longer pending: a late change is refused, not lost.
	if _, err := setAccess(st, inv.ID, 101, "member", tasksWrite, now.Add(time.Minute)); !errors.Is(err, platformstore.ErrInviteNotFound) {
		t.Fatalf("change after accept = %v, want ErrInviteNotFound", err)
	}
}

// The pending sign-up path (the claim in the accept commit) stages the access as locked the same way.
func TestInviteAccessChangedBeforeClaimOfPendingSignUp(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "half", now)
	inv := accessInvite(t, st, "half@x.io", "member", tasksWrite, 'i', now)
	defer st.SetAcceptReservedHook(func(int64) {
		if _, err := setAccess(st, inv.ID, 101, "member", filesRead, now); err != nil {
			t.Errorf("change between the steps: %v", err)
		}
	})()
	rec := &stagings{}
	res, err := st.AcceptInvite(context.Background(), rec.params(platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(time.Minute),
		PasswordMatches: func(string) bool { return false }, NewPasswordHash: "typed-at-accept",
		ProviderCode: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}}))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprint([]string{"stage member " + filesRead, "enable"}); rec.steps() != want || res.UserID != su.UserID {
		t.Fatalf("steps = %s (user %d), want %s", rec.steps(), res.UserID, want)
	}
	if m := membership(t, st, "half@x.io"); m != "member active" {
		t.Fatalf("membership = %s", m)
	}
}

// A change saved while the accept commit stages the row waits for that commit, then finds the invite
// spent: what was staged is what the member joined with, and the owner is told the invite is gone.
func TestInviteAccessChangeDuringStagingWaitsForTheAccept(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dan@x.io', 'dan', 'pw', 'active')`); err != nil {
		t.Fatal(err)
	}
	inv := accessInvite(t, st, "dan@x.io", "member", tasksWrite, 'd', now)
	changed := make(chan error, 1)
	rec := &stagings{during: func() {
		go func() {
			_, err := setAccess(st, inv.ID, 101, "member", tasksRead, now)
			changed <- err
		}()
		select {
		case err := <-changed:
			t.Errorf("the change landed while the accept held the invite: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	}}
	_, err := st.AcceptInvite(context.Background(), rec.params(platformstore.AcceptParams{TokenHash: hex64('d'), Now: now.Add(time.Minute),
		PasswordMatches: func(h string) bool { return h == "pw" },
		ProviderCode:    platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := <-changed; !errors.Is(err, platformstore.ErrInviteNotFound) {
		t.Fatalf("change during the staging = %v, want ErrInviteNotFound after the accept", err)
	}
	if want := fmt.Sprint([]string{"stage member " + tasksWrite, "enable"}); rec.steps() != want {
		t.Fatalf("steps = %s, want %s", rec.steps(), want)
	}
	if m := membership(t, st, "dan@x.io"); m != "member active" {
		t.Fatalf("membership = %s", m)
	}
}

// Codex №1: two accepts of one link, the owner cutting the invite between them. The first reserves
// with the old wide access and stalls before its accept commit; the owner cuts the invite; the second
// accept joins with the cut access; the first, resumed, finds the invite spent and never writes the
// member's row (nothing it reserved can be staged or enabled later).
func TestInviteTwoAcceptsWithACutBetween(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dan@x.io', 'dan', 'pw', 'active')`); err != nil {
		t.Fatal(err)
	}
	inv := accessInvite(t, st, "dan@x.io", "owner", tasksWrite, 'd', now)
	var calls atomic.Int32
	held, release := make(chan struct{}), make(chan struct{})
	defer st.SetAcceptReservedHook(func(int64) {
		if calls.Add(1) == 1 {
			close(held)
			<-release
		}
	})()
	accept := func(r *stagings) (platformstore.AcceptResult, error) {
		return st.AcceptInvite(context.Background(), r.params(platformstore.AcceptParams{TokenHash: hex64('d'), Now: now.Add(time.Minute),
			PasswordMatches: func(h string) bool { return h == "pw" },
			ProviderCode:    platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}}))
	}
	first, second := &stagings{}, &stagings{}
	firstErr := make(chan error, 1)
	go func() {
		_, err := accept(first)
		firstErr <- err
	}()
	<-held
	if _, err := setAccess(st, inv.ID, 101, "member", tasksRead, now); err != nil {
		t.Fatalf("cut between the accepts: %v", err)
	}
	if _, err := accept(second); err != nil {
		t.Fatalf("second accept: %v", err)
	}
	close(release)
	if err := <-firstErr; !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("the stalled first accept = %v, want ErrTokenInvalid", err)
	}
	if first.steps() != "[]" {
		t.Fatalf("the stalled first accept wrote the row: %s", first.steps())
	}
	if want := fmt.Sprint([]string{"stage member " + tasksRead, "enable"}); second.steps() != want {
		t.Fatalf("second accept steps = %s, want %s", second.steps(), want)
	}
	if m := membership(t, st, "dan@x.io"); m != "member active" {
		t.Fatalf("membership = %s, want the cut member access", m)
	}
}
