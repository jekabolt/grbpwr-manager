package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// resetDoor is the «forgot password» door to one address, with the letters' cap of the platform
// (platformauth.MaxLettersPerEmailHr), and the reset links of its account.
type resetDoor struct {
	t      *testing.T
	st     *platformstore.Store
	email  string
	userID int64
}

const resetPerAddress, resetByOwner = 3, 2 // platformauth.MaxLettersPerEmailHr, MaxOwnerResetLettersHr

func resetLetter(h byte, at time.Time) platformstore.MakeLetter {
	return func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
		return platformstore.NewToken{Purpose: "reset", TokenHash: hex64(h), CodeHash: hex64(h - 32), ExpiresAt: at.Add(time.Hour)},
			platformstore.Letter{Template: "reset", Link: "https://beta.example/reset#token=x", Code: "123456"}, nil
	}
}

func (d resetDoor) forgot(h byte, at time.Time) bool {
	d.t.Helper()
	sent, err := d.st.RequestPasswordReset(context.Background(), d.email, at, resetPerAddress, resetLetter(h, at))
	if err != nil {
		d.t.Fatalf("forgot password: %v", err)
	}
	return sent
}

func (d resetDoor) live(h byte, at time.Time) bool {
	d.t.Helper()
	return countRows(d.t, d.st, `SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'reset'
AND token_hash = ? AND used_at IS NULL AND expires_at > ?`, d.userID, hex64(h), at) == 1
}

func (d resetDoor) letters() int {
	d.t.Helper()
	return countRows(d.t, d.st, `SELECT COUNT(*) FROM platform_email WHERE to_email = ? AND template = 'reset'`, d.email)
}

func ownerResetAlfa(st *platformstore.Store, h byte, at time.Time) error {
	_, err := st.SendMemberReset(context.Background(), platformstore.MemberPasswordParams{TeamID: 5, UserID: 104,
		Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: resetByOwner, IP: "203.0.113.9", Letter: resetLetter(h, at)})
	return err
}

// The reset letters have two caps an hour: the cap since the account's last password change, and
// twice it in all. A change expires every reset link before it, so those letters hold no place in
// the first: three «forgot password» letters by anyone, then an owner's set, and the owner's reset
// and the person's own request get a letter again, whose link works. The second never resets: the
// window holds six letters at most however often the password changes, until its oldest letter is
// an hour old. With no change between, the first cap holds, and its latest letter's link stays live.
func TestResetCapCountsFromLastPasswordChange(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	d := resetDoor{t: t, st: st, email: "new@x.io", userID: 104}

	for i := 0; i < resetPerAddress; i++ {
		if !d.forgot(byte('m'+i), now.Add(time.Duration(1+i)*time.Minute)) {
			t.Fatalf("forgot password %d did not go", i)
		}
	}
	if d.forgot('p', now.Add(4*time.Minute)) {
		t.Fatal("forgot password over the cap went with no change")
	}
	if err := ownerResetAlfa(st, 'q', now.Add(4*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset with the cap full = %v, want ErrLetterCap", err)
	}
	if !d.live('o', now.Add(4*time.Minute)) {
		t.Fatal("with the cap full the latest letter's link is not live")
	}

	if _, err := setByAlfa(st, 106, tpw(1), now.Add(5*time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	if d.live('o', now.Add(5*time.Minute)) {
		t.Fatal("a reset link outlived the set")
	}
	if err := ownerResetAlfa(st, 'r', now.Add(6*time.Minute)); err != nil {
		t.Fatalf("owner reset after the set: %v", err)
	}
	// Four in the window: the owner's whole cap in all (twice resetByOwner), one since the set.
	if err := ownerResetAlfa(st, 'v', now.Add(6*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset with four in the window = %v, want ErrLetterCap", err)
	}
	if !d.forgot('s', now.Add(7*time.Minute)) || !d.forgot('t', now.Add(8*time.Minute)) {
		t.Fatal("forgot password after the set did not go")
	}
	// Three since the set, six in the window: full for both doors.
	if d.forgot('u', now.Add(9*time.Minute)) {
		t.Fatal("forgot password over the cap went after the set")
	}
	// The latest letter's link works, and the reset by it lifts the mark.
	if _, err := st.ResetByLink(ctx, hex64('t'), tpw(2), now.Add(10*time.Minute)); err != nil {
		t.Fatalf("reset by the latest letter: %v", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = 104 AND password_set_team IS NULL`); n != 1 {
		t.Fatal("the reset by letter left the mark")
	}
	// The reset is a password change too, but the window still holds six.
	if d.forgot('w', now.Add(11*time.Minute)) {
		t.Fatal("forgot password went with six letters in the window")
	}
	if err := ownerResetAlfa(st, 'x', now.Add(11*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset with six in the window = %v, want ErrLetterCap", err)
	}
	// The oldest letter an hour old: a place again.
	if !d.forgot('y', now.Add(time.Hour+time.Minute+time.Second)) {
		t.Fatal("forgot password did not go once the oldest letter left the window")
	}
	if n := d.letters(); n != 7 {
		t.Fatalf("reset letters = %d, want 7", n)
	}
}

// An owner who set the password knows it and can change it as the person, over and over: each own
// change expires the person's reset links and frees the places since the change, never the window.
// So letters to the address stop at six an hour, and an owner's reset letter waits as well.
func TestResetCapHoldsAcrossOwnChanges(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	d := resetDoor{t: t, st: st, email: "new@x.io", userID: 104}
	if _, err := setByAlfa(st, 106, tpw(1), now.Add(time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 104, NULL, 'root')`, sid("own104"))
	own := func(n int, at time.Time) {
		t.Helper()
		if _, err := st.ChangePassword(ctx, platformstore.PasswordChange{UserID: 104, Hash: tpw(10 + n), KeepChain: sid("own104"),
			Live: s23Live(at), Verify: func(string, bool) error { return nil }, Now: at}); err != nil {
			t.Fatalf("own change %d: %v", n, err)
		}
	}

	for i, h := range []byte("abc") {
		if !d.forgot(h, now.Add(time.Duration(2+i)*time.Minute)) {
			t.Fatalf("forgot password %c did not go", h)
		}
	}
	if d.forgot('d', now.Add(5*time.Minute)) {
		t.Fatal("forgot password over the cap went")
	}
	own(1, now.Add(6*time.Minute))
	if d.live('c', now.Add(6*time.Minute)) {
		t.Fatal("a reset link outlived the own change")
	}
	for i, h := range []byte("efg") {
		if !d.forgot(h, now.Add(time.Duration(7+i)*time.Minute)) {
			t.Fatalf("forgot password %c after the own change did not go", h)
		}
	}
	for i, h := range []byte("hij") {
		own(2+i, now.Add(time.Duration(10+2*i)*time.Minute))
		if d.forgot(h, now.Add(time.Duration(11+2*i)*time.Minute)) {
			t.Fatalf("forgot password %c went after own change %d with six in the window", h, 2+i)
		}
	}
	if d.live('g', now.Add(16*time.Minute)) {
		t.Fatal("a reset link outlived the later own changes")
	}
	if err := ownerResetAlfa(st, 'k', now.Add(16*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset with six in the window = %v, want ErrLetterCap", err)
	}
	if n := d.letters(); n != 6 {
		t.Fatalf("reset letters = %d, want 6", n)
	}
}

// The master password writes a team #1 account's password by someone else's hand: it expires the
// account's reset links (a stranger holding an older one must not take the account back), frees the
// places since it, and never the window.
func TestResetCapHoldsAcrossMasterWrites(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ids := seedTeamOneChange(t, st)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	d := resetDoor{t: t, st: st, email: "plain@x.io", userID: ids["plain"]}

	for i, h := range []byte("abc") {
		if !d.forgot(h, now.Add(time.Duration(1+i)*time.Minute)) {
			t.Fatalf("forgot password %c did not go", h)
		}
	}
	if d.forgot('d', now.Add(4*time.Minute)) {
		t.Fatal("forgot password over the cap went")
	}
	if _, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(3), now.Add(5*time.Minute))); err != nil {
		t.Fatalf("master write: %v", err)
	}
	if d.live('c', now.Add(5*time.Minute)) {
		t.Fatal("a reset link outlived the master write")
	}
	for i, h := range []byte("efg") {
		if !d.forgot(h, now.Add(time.Duration(6+i)*time.Minute)) {
			t.Fatalf("forgot password %c after the master write did not go", h)
		}
	}
	if !d.live('g', now.Add(9*time.Minute)) {
		t.Fatal("the latest letter's link is not live")
	}
	if _, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(4), now.Add(10*time.Minute))); err != nil {
		t.Fatalf("second master write: %v", err)
	}
	if d.forgot('h', now.Add(11*time.Minute)) {
		t.Fatal("forgot password went after a second master write with six in the window")
	}
	if n := d.letters(); n != 6 {
		t.Fatalf("reset letters = %d, want 6", n)
	}
}

// A «forgot password» reads its time before the account's lock. One that waited behind a password
// change, or reads the same millisecond, is sent just after the change: it counts since the change
// and its link lives its whole hour from the letter.
func TestResetLetterLandsAfterTheChangeItWaitedFor(t *testing.T) {
	st := openFresh(t)
	now, _ := seedSetTeam(t, st)
	d := resetDoor{t: t, st: st, email: "new@x.io", userID: 104}
	changed := now.Add(5 * time.Minute)
	if _, err := setByAlfa(st, 106, tpw(1), changed); err != nil {
		t.Fatalf("set: %v", err)
	}
	for i, at := range []time.Time{changed.Add(-time.Second), changed, changed.Add(-2 * time.Second)} {
		if !d.forgot(byte('a'+i), at) {
			t.Fatalf("forgot password %d did not go", i)
		}
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email e JOIN platform_user u ON u.id = 104
WHERE e.to_email = 'new@x.io' AND e.template = 'reset' AND e.created_at > u.password_changed_at`); n != 3 {
		t.Fatalf("letters after the change = %d, want 3", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE user_id = 104 AND purpose = 'reset'
AND expires_at >= created_at + INTERVAL 1 HOUR`); n != 3 {
		t.Fatalf("links living an hour from their letter = %d, want 3", n)
	}
	if !d.live('c', changed) {
		t.Fatal("the latest letter's link is not live")
	}
	if d.forgot('d', changed.Add(-time.Second)) {
		t.Fatal("a fourth letter since the change went")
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
