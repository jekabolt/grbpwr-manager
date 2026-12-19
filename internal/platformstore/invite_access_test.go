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

// stagings records each staging of the member's row and the enable, in order.
type stagings struct {
	log []string
	// edit runs inside the n-th staging (1-based), between the reservation and the accept commit.
	edit func(n int) error
}

func (s *stagings) params(p platformstore.AcceptParams) platformstore.AcceptParams {
	p.Stage = func(_ context.Context, inv platformstore.Invite, _ string) error {
		s.log = append(s.log, "stage "+inv.Role+" "+compact(inv.Permissions))
		if s.edit != nil {
			return s.edit(len(s.log))
		}
		return nil
	}
	p.Enable = func(context.Context, platformstore.Invite, int64, string) (bool, error) {
		s.log = append(s.log, "enable")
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

// The race with the three-step accept: an access change committed after the accept staged the
// member's row (reserve → stage → [change] → accept) is never lost and never leaves more than the
// owner saved. The accept commit finds the change and stages the row again with the new access, then
// finishes: an owner invite cut down to a member with read rights joins as that member.
func TestInviteAccessChangedBetweenStageAndAccept(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	inv := accessInvite(t, st, "dan@x.io", "owner", tasksWrite, 'd', now)
	rec := &stagings{edit: func(n int) error {
		if n == 1 {
			_, err := setAccess(st, inv.ID, 101, "member", tasksRead, now)
			return err
		}
		return nil
	}}
	res, err := st.AcceptInvite(context.Background(), rec.params(platformstore.AcceptParams{TokenHash: hex64('d'), Now: now.Add(time.Minute),
		NewPasswordHash: "typed", Handle: "dan", TermsVersion: "v1",
		Handoff: platformstore.NewToken{TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"stage owner " + tasksWrite, "stage member " + tasksRead, "enable"}
	if fmt.Sprint(rec.log) != fmt.Sprint(want) {
		t.Fatalf("steps = %q, want %q", rec.log, want)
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

// The pending sign-up path (the claim in the accept commit) checks the access the same way.
func TestInviteAccessChangedDuringClaimOfPendingSignUp(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "half", now)
	inv := accessInvite(t, st, "half@x.io", "member", tasksWrite, 'i', now)
	rec := &stagings{edit: func(n int) error {
		if n == 1 {
			_, err := setAccess(st, inv.ID, 101, "member", filesRead, now)
			return err
		}
		return nil
	}}
	res, err := st.AcceptInvite(context.Background(), rec.params(platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(time.Minute),
		PasswordMatches: func(string) bool { return false }, NewPasswordHash: "typed-at-accept",
		Handoff: platformstore.NewToken{TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"stage member " + tasksWrite, "stage member " + filesRead, "enable"}
	if fmt.Sprint(rec.log) != fmt.Sprint(want) || res.UserID != su.UserID {
		t.Fatalf("steps = %q (user %d), want %q", rec.log, res.UserID, want)
	}
	if m := membership(t, st, "half@x.io"); m != "member active" {
		t.Fatalf("membership = %s", m)
	}
}

// An owner who keeps changing the invite while it is accepted: after inviteAccessRounds stagings the
// accept refuses honestly (ErrInviteChanged), consumes nothing and leaves the member out; the same
// link then joins with the access saved last.
func TestInviteAccessKeepsChangingRefusesThenRetryJoins(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dan@x.io', 'dan', 'pw', 'active')`); err != nil {
		t.Fatal(err)
	}
	inv := accessInvite(t, st, "dan@x.io", "member", tasksWrite, 'd', now)
	flip := []string{tasksRead, filesRead, tasksWrite, tasksRead}
	rec := &stagings{edit: func(n int) error {
		_, err := setAccess(st, inv.ID, 101, "member", flip[n-1], now)
		return err
	}}
	accept := func(r *stagings) (platformstore.AcceptResult, error) {
		return st.AcceptInvite(context.Background(), r.params(platformstore.AcceptParams{TokenHash: hex64('d'), Now: now.Add(time.Minute),
			PasswordMatches: func(h string) bool { return h == "pw" },
			Handoff:         platformstore.NewToken{TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}}))
	}
	if _, err := accept(rec); !errors.Is(err, platformstore.ErrInviteChanged) {
		t.Fatalf("accept under constant change = %v, want ErrInviteChanged", err)
	}
	if len(rec.log) != 3 || strings.Contains(strings.Join(rec.log, ","), "enable") {
		t.Fatalf("steps = %q, want three stagings and no enable", rec.log)
	}
	if m := membership(t, st, "dan@x.io"); m != "member joining" {
		t.Fatalf("membership = %s, want the reservation only", m)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NULL AND revoked_at IS NULL`, inv.ID); n != 1 {
		t.Fatal("the refused accept consumed the invite")
	}
	again := &stagings{}
	if _, err := accept(again); err != nil {
		t.Fatal(err)
	}
	// The third staging saved flip[2] last: the retry stages exactly that.
	want := []string{"stage member " + flip[2], "enable"}
	if fmt.Sprint(again.log) != fmt.Sprint(want) {
		t.Fatalf("retry steps = %q, want %q", again.log, want)
	}
	if m := membership(t, st, "dan@x.io"); m != "member active" {
		t.Fatalf("membership after the retry = %s", m)
	}
}
