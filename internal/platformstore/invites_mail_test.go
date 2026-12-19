package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// accounts-flow S1: invite and reset branches found by the lane walk.

func s1Invite(t *testing.T, st *platformstore.Store, team int64, email string, h byte, now time.Time) platformstore.TeamInvite {
	t.Helper()
	inv, err := st.UpsertInvite(context.Background(), platformstore.InviteParams{
		TeamID: team, Email: email, Role: "member", Permissions: []byte(`[]`), TokenHash: hex64(h),
		ExpiresAt: now.Add(time.Hour), Actor: platformstore.Actor{UserID: 101}, Now: now, MaxPerHour: 10,
		Letter: platformstore.Letter{To: email, Template: "invite"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func s1Resend(st *platformstore.Store, team, inviteID int64, h byte, now time.Time) error {
	return st.ResendInvite(context.Background(), platformstore.ResendParams{TeamID: team, InviteID: inviteID,
		Actor: platformstore.Actor{UserID: 101}, TokenHash: hex64(h), ExpiresAt: now.Add(time.Hour), Now: now, MaxPerHour: 10,
		Letter: func(platformstore.TeamInvite) platformstore.Letter { return platformstore.Letter{Template: "invite"} }})
}

func s1Bounced(t *testing.T, st *platformstore.Store, team int64, email string) bool {
	t.Helper()
	inv, err := st.OpenInvites(context.Background(), team)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range inv {
		if i.Email == email {
			return i.Bounced
		}
	}
	t.Fatal("invite not listed")
	return false
}

// A letter the worker gave up on (the provider refused it, five attempts failed, the team was
// unavailable) never reached the inbox: the invite says so, as for a bounce, so the owner resends.
func TestInviteFailedLetterShowsBounced(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const to = "never@x.test"
	inv := s1Invite(t, st, 2, to, 'a', now)
	if s1Bounced(t, st, 2, to) {
		t.Fatal("queued letter shown as bounced")
	}
	for _, c := range []struct {
		set  string
		want bool
	}{
		{`status = 'sent', delivery = 'delayed', last_error = NULL`, false},
		{`status = 'sent', delivery = 'soft_bounce', last_error = NULL`, false},
		{`status = 'sent', delivery = 'failed', last_error = NULL`, true},
		{`status = 'failed', delivery = NULL, last_error = 'resend: 422 invalid to'`, true},
		{`status = 'failed', delivery = NULL, last_error = 'team unavailable'`, true},
		{`status = 'pending', delivery = NULL, last_error = 'resend: 500'`, false},
		{`status = 'sent', delivery = 'delivered', last_error = NULL`, false},
	} {
		if _, err := st.DB().Exec(`UPDATE platform_email SET `+c.set+` WHERE invite_id = ?`, inv.ID); err != nil {
			t.Fatal(err)
		}
		if got := s1Bounced(t, st, 2, to); got != c.want {
			t.Fatalf("%s: bounced = %v, want %v", c.set, got, c.want)
		}
	}
}

// A re-send writes a letter only for an active team (as an invite does) and not to someone who
// became a member meanwhile.
func TestResendInviteGuards(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const to = "carl@x.io"
	inv := s1Invite(t, st, 2, to, 'a', now)
	letters := func() int {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE invite_id = ?`, inv.ID)
	}
	for _, status := range []string{"suspended", "deleted"} {
		if _, err := st.DB().Exec(`UPDATE team SET status = ? WHERE id = 2`, status); err != nil {
			t.Fatal(err)
		}
		if err := s1Resend(st, 2, inv.ID, 'b', now.Add(time.Minute)); !errors.Is(err, platformstore.ErrWrongTeamStatus) {
			t.Fatalf("resend on a %s team: %v, want ErrWrongTeamStatus", status, err)
		}
	}
	if _, err := st.DB().Exec(`UPDATE team SET status = 'active' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if n := letters(); n != 1 {
		t.Fatalf("letters after refused re-sends = %d, want 1", n)
	}
	if err := s1Resend(st, 2, inv.ID, 'c', now.Add(time.Minute)); err != nil {
		t.Fatalf("resend on an active team: %v", err)
	}
	if n := letters(); n != 2 {
		t.Fatalf("letters after a re-send = %d, want 2", n)
	}
	// Carl joins another way (here: a membership row); the open invite cannot be re-sent.
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (110, 'carl@x.io', 'carl', 'h', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 110, 'member', 'active')`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s1Resend(st, 2, inv.ID, 'd', now.Add(2*time.Minute)); !errors.Is(err, platformstore.ErrAlreadyMember) {
		t.Fatalf("resend to a member: %v, want ErrAlreadyMember", err)
	}
	if n := letters(); n != 2 {
		t.Fatalf("letters after the member re-send = %d, want 2", n)
	}
}

// Only the newest reset letter of an account works: each new one retires the one before, and the
// reset itself uses it up. An older link never sets the password again.
func TestResetOnlyNewestLetterWorks(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	letter := func(h byte) platformstore.MakeLetter {
		return func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "reset", TokenHash: hex64(h), CodeHash: "code-" + string(h), ExpiresAt: now.Add(time.Hour)},
				platformstore.Letter{To: "bob@x.io", Template: "reset"}, nil
		}
	}
	for i, h := range []byte{'r', 's', 't'} {
		if sent, err := st.RequestPasswordReset(ctx, "bob@x.io", now.Add(time.Duration(i)*time.Second), 10, letter(h)); err != nil || !sent {
			t.Fatalf("reset letter %c = %v, %v", h, sent, err)
		}
	}
	at := now.Add(time.Minute)
	for h, want := range map[byte]bool{'r': false, 's': false, 't': true} {
		if live, err := st.ResetLinkLive(ctx, hex64(h), at); err != nil || live != want {
			t.Fatalf("reset link %c before the reset: live %v (want %v), %v", h, live, want, err)
		}
	}
	if _, err := st.ResetByLink(ctx, hex64('s'), "old-letter-hash", at); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("older reset link: %v, want ErrTokenInvalid", err)
	}
	if _, err := st.ResetByLink(ctx, hex64('t'), "new-hash", at); err != nil {
		t.Fatalf("reset by the newest letter: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 102 AND purpose = 'reset' AND used_at IS NULL`); n != 0 {
		t.Fatalf("unused reset letters after the reset = %d, want 0", n)
	}
	if _, err := st.ResetByLink(ctx, hex64('t'), "again-hash", at.Add(time.Second)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("used reset link: %v, want ErrTokenInvalid", err)
	}
}

// An invite accepted with a password by an address whose sign-up was never confirmed claims the
// account as a provider sign-in or a repeated sign-up does: the sign-up's pending team, join intent
// and confirm letters go with the password that whoever signed up typed.
func TestInviteAcceptClaimsPendingSignUp(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "half", now)
	if _, err := st.DB().Exec(`INSERT INTO platform_join_intent (user_id, team_id, gen, created_at) VALUES (?, 2, 1, ?)`,
		su.UserID, now); err != nil {
		t.Fatal(err)
	}
	s1Invite(t, st, 2, "half@x.io", 'i', now)
	res, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(time.Minute),
		NewPasswordHash: "typed-at-accept",
		Handoff:         platformstore.NewToken{TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}})
	if err != nil || res.UserID != su.UserID || res.TeamSlug != "acme" {
		t.Fatalf("accept by the pending address = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'active' AND password_hash = 'typed-at-accept'
AND email_verified_at IS NOT NULL`, su.UserID); n != 1 {
		t.Fatal("account not active with the password typed at accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE id = ?`, su.TeamID); n != 0 {
		t.Fatal("the sign-up's pending team survived the claim")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_join_intent WHERE user_id = ?`, su.UserID); n != 0 {
		t.Fatal("the sign-up's join intent survived the claim")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose IN ('verify', 'verify_join') AND used_at IS NULL`,
		su.UserID); n != 0 {
		t.Fatalf("live confirm letters after the claim = %d, want 0", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`, su.UserID); n != 1 {
		t.Fatal("not an active member of the inviting team")
	}
	if _, err := st.VerifyByLink(ctx, "t-half", now.Add(2*time.Minute),
		platformstore.NewToken{Purpose: "handoff", TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}, "", platformstore.Review{}); err == nil {
		t.Fatal("the sign-up's confirm letter still works after the claim")
	}
}
