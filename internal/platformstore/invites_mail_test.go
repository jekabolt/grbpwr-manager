package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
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
		Handoff:         platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)}})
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
		platformstore.NewToken{Purpose: "handoff", CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}, "", platformstore.Review{}); err == nil {
		t.Fatal("the sign-up's confirm letter still works after the claim")
	}
}

// s1SignUpIntact: the half-finished sign-up of su is as it was before an accept that failed: the
// account pending with its own password, its pending team, its join intent and its confirm letter.
func s1SignUpIntact(t *testing.T, st *platformstore.Store, su platformstore.SignUpResult) {
	t.Helper()
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'pending' AND password_hash = 'h'`,
		su.UserID); n != 1 {
		t.Fatal("the failed accept changed the pending account (status or password)")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE id = ? AND status = 'pending'`, su.TeamID); n != 1 {
		t.Fatal("the failed accept deleted the sign-up's pending team")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_join_intent WHERE user_id = ?`, su.UserID); n != 1 {
		t.Fatal("the failed accept deleted the sign-up's join intent")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'verify' AND used_at IS NULL`,
		su.UserID); n != 1 {
		t.Fatal("the failed accept spent the sign-up's confirm letter")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`,
		su.UserID); n != 0 {
		t.Fatal("the failed accept made a member")
	}
}

// An accept that fails after the reservation (the team admins row cannot be written, or the invite
// is resent or revoked between the steps) leaves the person's pending sign-up whole; the invite is
// still accepted afterwards, and only then is the sign-up claimed.
func TestInviteAcceptFailureAfterReserveKeepsSignUp(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "half", now)
	if _, err := st.DB().Exec(`INSERT INTO platform_join_intent (user_id, team_id, gen, created_at) VALUES (?, 2, 1, ?)`,
		su.UserID, now); err != nil {
		t.Fatal(err)
	}
	inv := s1Invite(t, st, 2, "half@x.io", 'i', now)
	accept := func(h byte, at time.Time, stage func(context.Context, tenant.Team, platformstore.Invite, string) error) (platformstore.AcceptResult, error) {
		return st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64(h), Now: at,
			PasswordMatches: func(hash string) bool { return hash == "typed-at-accept" },
			NewPasswordHash: "typed-at-accept",
			Handoff:         platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: at.Add(time.Hour)},
			Stage:           stage})
	}

	// The team admins row cannot be written.
	if _, err := accept('i', now.Add(time.Minute), func(context.Context, tenant.Team, platformstore.Invite, string) error {
		return errors.New("team database down")
	}); err == nil {
		t.Fatal("accept with a failing team admins row succeeded")
	}
	s1SignUpIntact(t, st, su)
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NULL`, inv.ID); n != 1 {
		t.Fatal("the failed accept consumed the invite")
	}

	// The invite is resent between the steps: the old link stops, the sign-up stays.
	undo := s1Between(t, st, func() error { return s1Resend(st, 2, inv.ID, 'k', now.Add(2*time.Minute)) })
	if _, err := accept('i', now.Add(2*time.Minute), s1NoStage); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("accept of a link resent between the steps = %v, want ErrTokenInvalid", err)
	}
	undo()
	s1SignUpIntact(t, st, su)

	// The resent invite is accepted: now the sign-up is claimed.
	res, err := accept('k', now.Add(3*time.Minute), nil)
	if err != nil || res.UserID != su.UserID || res.TeamSlug != "acme" {
		t.Fatalf("accept after the failures = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'active' AND password_hash = 'typed-at-accept'`,
		su.UserID); n != 1 {
		t.Fatal("account not claimed by the successful accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE id = ?`, su.TeamID); n != 0 {
		t.Fatal("the sign-up's pending team survived the successful accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_join_intent WHERE user_id = ?`, su.UserID); n != 0 {
		t.Fatal("the sign-up's join intent survived the successful accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`, su.UserID); n != 1 {
		t.Fatal("not an active member after the successful accept")
	}
}

// The invite is revoked between the steps: refused, and the sign-up is whole.
func TestInviteAcceptRevokedAfterReserveKeepsSignUp(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "half", now)
	if _, err := st.DB().Exec(`INSERT INTO platform_join_intent (user_id, team_id, gen, created_at) VALUES (?, 2, 1, ?)`,
		su.UserID, now); err != nil {
		t.Fatal(err)
	}
	inv := s1Invite(t, st, 2, "half@x.io", 'i', now)
	defer s1Between(t, st, func() error {
		return st.RevokeInvite(ctx, 2, inv.ID, platformstore.Actor{UserID: 101}, now.Add(time.Minute))
	})()
	_, err := st.AcceptInvite(ctx, platformstore.AcceptParams{TokenHash: hex64('i'), Now: now.Add(time.Minute),
		PasswordMatches: func(string) bool { return false }, NewPasswordHash: "typed-at-accept",
		Handoff: platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: now.Add(time.Hour)},
		Stage:   s1NoStage})
	if !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("accept of an invite revoked between the steps = %v, want ErrTokenInvalid", err)
	}
	s1SignUpIntact(t, st, su)
}

// s1Between runs f between an accept's reservation and its accept commit (the store's test seam) and
// returns the undo; an error from f fails the test.
func s1Between(t *testing.T, st *platformstore.Store, f func() error) (undo func()) {
	t.Helper()
	return st.SetAcceptReservedHook(func(int64) {
		if err := f(); err != nil {
			t.Errorf("between the steps: %v", err)
		}
	})
}

// s1NoStage stages nothing (the team admins row is not part of the test).
func s1NoStage(context.Context, tenant.Team, platformstore.Invite, string) error { return nil }

// s1ProviderAccept accepts the invite of link h with a verified Google sign-in for half@x.io (subject
// half-sub), with stage as the accept commit's staging.
func s1ProviderAccept(st *platformstore.Store, h byte, at time.Time,
	stage func(context.Context, tenant.Team, platformstore.Invite, string) error) (platformstore.AcceptResult, error) {
	return st.AcceptInvite(context.Background(), platformstore.AcceptParams{TokenHash: hex64(h), Now: at,
		HandleBase:    "half",
		Provider:      ptrProvider(google("half-sub", "half@x.io", true, true)),
		ProviderEmail: "half@x.io",
		UnusableHash:  func() (string, error) { return "!unusable", nil },
		Handoff:       platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('j'), ExpiresAt: at.Add(time.Hour)},
		Stage:         stage})
}

// s1NoIdentity: the failed provider accept linked nothing.
func s1NoIdentity(t *testing.T, st *platformstore.Store) {
	t.Helper()
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE subject = 'half-sub'`); n != 0 {
		t.Fatalf("the failed provider accept linked the identity (%d rows)", n)
	}
}

func s1PendingWithIntent(t *testing.T, st *platformstore.Store, now time.Time) platformstore.SignUpResult {
	t.Helper()
	su := signUpPending(t, st, "half", now)
	if _, err := st.DB().Exec(`INSERT INTO platform_join_intent (user_id, team_id, gen, created_at) VALUES (?, 2, 1, ?)`,
		su.UserID, now); err != nil {
		t.Fatal(err)
	}
	return su
}

// The provider path keeps the same order as the password path: an accept through Google or Apple
// that fails after the reservation (the team admins row cannot be written, the invite is resent or
// revoked between the steps) leaves the pending sign-up whole and the identity unlinked; the claim
// and the link happen only in the commit that consumes the invite.
func TestProviderInviteFailureAfterReserveKeepsSignUp(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := s1PendingWithIntent(t, st, now)
	inv := s1Invite(t, st, 2, "half@x.io", 'i', now)

	if _, err := s1ProviderAccept(st, 'i', now.Add(time.Minute), func(context.Context, tenant.Team, platformstore.Invite, string) error {
		return errors.New("team database down")
	}); err == nil {
		t.Fatal("provider accept with a failing team admins row succeeded")
	}
	s1SignUpIntact(t, st, su)
	s1NoIdentity(t, st)
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_invite WHERE id = ? AND accepted_at IS NULL`, inv.ID); n != 1 {
		t.Fatal("the failed provider accept consumed the invite")
	}

	undo := s1Between(t, st, func() error { return s1Resend(st, 2, inv.ID, 'k', now.Add(2*time.Minute)) })
	if _, err := s1ProviderAccept(st, 'i', now.Add(2*time.Minute), s1NoStage); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("provider accept of a link resent between the steps = %v, want ErrTokenInvalid", err)
	}
	undo()
	s1SignUpIntact(t, st, su)
	s1NoIdentity(t, st)

	res, err := s1ProviderAccept(st, 'k', now.Add(3*time.Minute), nil)
	if err != nil || res.UserID != su.UserID || res.TeamSlug != "acme" {
		t.Fatalf("provider accept after the failures = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'active' AND password_hash = '!unusable'
AND email_verified_at IS NOT NULL`, su.UserID); n != 1 {
		t.Fatal("account not claimed by the successful provider accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE id = ?`, su.TeamID); n != 0 {
		t.Fatal("the sign-up's pending team survived the successful provider accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_join_intent WHERE user_id = ?`, su.UserID); n != 0 {
		t.Fatal("the sign-up's join intent survived the successful provider accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose IN ('verify', 'verify_join') AND used_at IS NULL`,
		su.UserID); n != 0 {
		t.Fatalf("live confirm letters after the provider claim = %d, want 0", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE subject = 'half-sub' AND user_id = ?`, su.UserID); n != 1 {
		t.Fatal("identity not linked by the successful provider accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`, su.UserID); n != 1 {
		t.Fatal("not an active member after the successful provider accept")
	}
	// The claim expires the account's codes; the accept's own sign-in code comes after it and works.
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'signin' AND team_id = 2
AND used_at IS NULL`, su.UserID); n != 1 {
		t.Fatal("the provider accept's sign-in code is missing or spent")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE actor_user_id = ? AND action = 'oauth_claimed_pending'`,
		su.UserID); n != 1 {
		t.Fatal("the provider claim was not audited once")
	}
}

func TestProviderInviteRevokedAfterReserveKeepsSignUp(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := s1PendingWithIntent(t, st, now)
	inv := s1Invite(t, st, 2, "half@x.io", 'i', now)
	defer s1Between(t, st, func() error {
		return st.RevokeInvite(ctx, 2, inv.ID, platformstore.Actor{UserID: 101}, now.Add(time.Minute))
	})()
	if _, err := s1ProviderAccept(st, 'i', now.Add(time.Minute), s1NoStage); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("provider accept of an invite revoked between the steps = %v, want ErrTokenInvalid", err)
	}
	s1SignUpIntact(t, st, su)
	s1NoIdentity(t, st)
}

// Between the steps the provider identity is linked to another account: the accept commit reads
// it again and refuses, the sign-up stays whole. The provider's word itself is the one verified
// sign-in of this call: the accept commit takes it from the call, never from a second presentation.
func TestProviderInviteIdentityTakenBetweenStepsKeepsSignUp(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := s1PendingWithIntent(t, st, now)
	s1Invite(t, st, 2, "half@x.io", 'i', now)
	defer s1Between(t, st, func() error {
		_, err := st.DB().Exec(`INSERT INTO platform_identity (user_id, provider, subject, created_at, last_login_at)
VALUES (102, 'google', 'half-sub', ?, ?)`, now, now)
		return err
	})()
	if _, err := s1ProviderAccept(st, 'i', now.Add(time.Minute), s1NoStage); !errors.Is(err, platformstore.ErrInviteMismatch) {
		t.Fatalf("provider accept with the identity taken between the steps = %v, want ErrInviteMismatch", err)
	}
	s1SignUpIntact(t, st, su)
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE subject = 'half-sub' AND user_id = 102`); n != 1 {
		t.Fatal("the other account's identity changed")
	}
}

// The sign-up is confirmed by its owner between the steps: the provider vouches for the email as it
// does for any active account, so the invite is accepted, the identity linked, the password kept.
func TestProviderInviteConfirmedBetweenStepsJoins(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := s1PendingWithIntent(t, st, now)
	s1Invite(t, st, 2, "half@x.io", 'i', now)
	defer s1Between(t, st, func() error {
		_, err := st.VerifyByLink(ctx, "t-half", now.Add(time.Minute),
			platformstore.NewToken{Purpose: "handoff", CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)}, "", platformstore.Review{})
		return err
	})()
	res, err := s1ProviderAccept(st, 'i', now.Add(time.Minute), s1NoStage)
	if err != nil || res.UserID != su.UserID || len(res.SIDs) != 0 {
		t.Fatalf("provider accept after a confirm between the steps = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'active' AND password_hash = 'h'`, su.UserID); n != 1 {
		t.Fatal("the confirmed account lost its password to the provider accept")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE subject = 'half-sub' AND user_id = ?`, su.UserID); n != 1 {
		t.Fatal("identity not linked")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = ? AND status = 'active'`, su.UserID); n != 1 {
		t.Fatal("not an active member")
	}
}
