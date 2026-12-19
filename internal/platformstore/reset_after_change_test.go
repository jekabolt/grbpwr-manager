package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// The reset letters' cap counts only the letters sent after the account's last password change: a
// change expires every reset link before it, so those letters hold no place. Three «forgot password»
// letters by anyone, then an owner's set: the owner's reset and the person's own request get a letter
// again, and its link works. With no change between, the cap holds as before, and its latest
// letter's link stays live.
func TestResetCapCountsFromLastPasswordChange(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	const perAddress, byOwner = 3, 2 // platformauth.MaxLettersPerEmailHr, MaxOwnerResetLettersHr
	letter := func(h byte, at time.Time) platformstore.MakeLetter {
		return func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "reset", TokenHash: hex64(h), CodeHash: hex64(h - 32), ExpiresAt: at.Add(time.Hour)},
				platformstore.Letter{Template: "reset", Link: "https://beta.example/reset#token=x", Code: "123456"}, nil
		}
	}
	forgot := func(h byte, at time.Time) bool {
		t.Helper()
		sent, err := st.RequestPasswordReset(ctx, "new@x.io", at, perAddress, letter(h, at))
		if err != nil {
			t.Fatalf("forgot password: %v", err)
		}
		return sent
	}
	ownerReset := func(h byte, at time.Time) error {
		_, err := st.SendMemberReset(ctx, platformstore.MemberPasswordParams{TeamID: 5, UserID: 104,
			Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: byOwner, IP: "203.0.113.9", Letter: letter(h, at)})
		return err
	}
	live := func(h byte, at time.Time) bool {
		return countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 104 AND purpose = 'reset'
AND token_hash = ? AND used_at IS NULL AND expires_at > ?`, hex64(h), at) == 1
	}

	for i := 0; i < perAddress; i++ {
		if !forgot(byte('m'+i), now.Add(time.Duration(1+i)*time.Minute)) {
			t.Fatalf("forgot password %d did not go", i)
		}
	}
	if forgot('p', now.Add(4*time.Minute)) {
		t.Fatal("forgot password over the cap went with no change")
	}
	if err := ownerReset('q', now.Add(4*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset with the cap full = %v, want ErrLetterCap", err)
	}
	if !live('o', now.Add(4*time.Minute)) {
		t.Fatal("with the cap full the latest letter's link is not live")
	}

	if _, err := setByAlfa(st, 106, tpw(1), now.Add(5*time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	if live('o', now.Add(5*time.Minute)) {
		t.Fatal("a reset link outlived the set")
	}
	if err := ownerReset('r', now.Add(6*time.Minute)); err != nil {
		t.Fatalf("owner reset after the set: %v", err)
	}
	if !forgot('s', now.Add(7*time.Minute)) || !forgot('t', now.Add(8*time.Minute)) {
		t.Fatal("forgot password after the set did not go")
	}
	// Three since the set: full again, for both doors.
	if forgot('u', now.Add(9*time.Minute)) {
		t.Fatal("forgot password over the cap went after the set")
	}
	if err := ownerReset('v', now.Add(9*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset over the cap after the set = %v, want ErrLetterCap", err)
	}
	// The latest letter's link works; the reset by it is a password change too and frees the places.
	if _, err := st.ResetByLink(ctx, hex64('t'), tpw(2), now.Add(10*time.Minute)); err != nil {
		t.Fatalf("reset by the latest letter: %v", err)
	}
	if !forgot('w', now.Add(11*time.Minute)) {
		t.Fatal("forgot password after the reset by letter did not go")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'new@x.io' AND template = 'reset'`); n != 7 {
		t.Fatalf("reset letters = %d, want 7", n)
	}
}

// A Google sign-in with the account's own address, verified and authoritative, links the identity
// and signs a marked account in: the provider proved the inbox, as a reset letter asks. The mark and
// the trail stay (whoever set the password still knows it), so a Google linked from inside a session
// stays refused. An address not verified or not vouched for is refused before any lookup, and an
// account with no email is never found by an address.
func TestProviderSignInByAddressKeepsMark(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	if _, err := setByAlfa(st, 106, tpw(1), now.Add(time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	s23Exec(t, st, `INSERT INTO platform_user (id, handle, password_hash, status, password_set_team, password_set_by, password_set_at)
VALUES (120, 'quiet', ?, 'active', 5, 106, ?)`, tpw(3), now)
	state := func(id int64) string {
		t.Helper()
		var s string
		if err := st.DB().Get(&s, `SELECT CONCAT(password_hash, '|', COALESCE(password_set_team, 0), '|',
COALESCE(password_set_by, 0), '|', password_set_at IS NOT NULL) FROM platform_user WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		return s
	}
	marked, quiet := state(104), state(120)
	if marked != tpw(1)+"|5|106|1" || quiet != tpw(3)+"|5|106|1" {
		t.Fatalf("seeded marks = %q, %q", marked, quiet)
	}
	identities := func(id int64) int {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ?`, id)
	}
	at := now.Add(2 * time.Minute)

	for i, in := range []platformstore.ProviderSignIn{google("g-104", "new@x.io", false, true), google("g-104", "new@x.io", true, false)} {
		if _, err := st.CompleteProviderSignIn(ctx, in, providerParams("new@x.io", at, byte('U'+i))); !errors.Is(err, platformstore.ErrProviderUnverified) {
			t.Fatalf("sign-in %d with an address not proved = %v, want ErrProviderUnverified", i, err)
		}
	}
	if n := identities(104); n != 0 {
		t.Fatalf("a refused sign-in linked %d identities", n)
	}

	res, err := st.CompleteProviderSignIn(ctx, google("g-104", "new@x.io", true, true), providerParams("new@x.io", at, 'W'))
	if err != nil || res.UserID != 104 || !res.Linked || res.Created || res.Claimed {
		t.Fatalf("sign-in by the proved address = %+v, %v", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = 104 AND provider = 'google' AND subject = 'g-104'`); n != 1 {
		t.Fatalf("identity rows = %d, want 1", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 104 AND purpose = 'signin' AND token_hash = ? AND used_at IS NULL`, hex64('W')); n != 1 {
		t.Fatalf("sign-in codes = %d, want 1", n)
	}
	if got := state(104); got != marked {
		t.Fatalf("the sign-in changed the mark or the password: %q, was %q", got, marked)
	}

	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("g104"))
	if err := st.CompleteGoogleLink(ctx, 104, sid("g104"), google("g-104b", "new@x.io", true, true), at.Add(time.Minute), at.Add(2*time.Minute)); !errors.Is(err, platformstore.ErrResetPasswordFirst) {
		t.Fatalf("link from inside a session while marked = %v, want ErrResetPasswordFirst", err)
	}

	res, err = st.CompleteProviderSignIn(ctx, google("g-quiet", "quiet@x.io", true, true), providerParams("quiet@x.io", at, 'X'))
	if err != nil || !res.Created || res.UserID == 120 {
		t.Fatalf("sign-in with an address nobody has = %+v, %v; want a new account", res, err)
	}
	if n := identities(120); n != 0 || state(120) != quiet {
		t.Fatalf("an account with no email was reached by an address: %d identities, %q", n, state(120))
	}
}
