package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// tpw is a well-formed hash: a password the person can type.
func tpw(n int) string { return fmt.Sprintf("PBKDF2$sha256$1000$c2FsdA==$dG9uZQ%d", n) }

func masterProof(string) platformstore.TeamOneProof { return platformstore.TeamOneProofMaster }

// seedTeamOneChange: team #1 with boss (super), plain (an email, nowhere else), twice (also in
// team 6), op (an operator) and nomail (no email); every one has one root session. Answers the ids.
func seedTeamOneChange(t *testing.T, st *platformstore.Store) map[string]int64 {
	t.Helper()
	ctx := context.Background()
	var admins []platformstore.TeamOneAdmin
	for _, h := range []string{"boss", "plain", "twice", "op", "nomail"} {
		admins = append(admins, platformstore.TeamOneAdmin{Username: h, PasswordHash: "h-" + h, Super: h == "boss"})
	}
	if err := st.EnsureTeamOne(ctx, "grbpwr_test", admins); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, a := range admins {
		var id int64
		if err := st.DB().Get(&id, `SELECT id FROM platform_user WHERE handle = ?`, a.Username); err != nil {
			t.Fatal(err)
		}
		ids[a.Username] = id
		s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, ?, NULL, 'root')`, sid("t"+a.Username), id)
	}
	s23Exec(t, st, `UPDATE platform_user SET email = 'plain@x.io', email_verified_at = '2026-11-01' WHERE id = ?`, ids["plain"])
	s23Exec(t, st, `UPDATE platform_user SET is_operator = 1 WHERE id = ?`, ids["op"])
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status) VALUES (6, 'other', 'Other', 'lk_t_other001', 'active')`)
	s23Exec(t, st, `INSERT INTO team_member (team_id, user_id, role, status) VALUES (6, ?, 'member', 'active')`, ids["twice"])
	return ids
}

func masterChange(handle, hash string, now time.Time) platformstore.TeamOneChange {
	return platformstore.TeamOneChange{Handle: handle, Hash: hash, Prove: masterProof, Now: now,
		Master: platformstore.TeamOneSet{IP: "203.0.113.7", Via: "master_password", Base: "beta.example"}}
}

// The old team #1 change proved only by the master password is someone else's hand on the account:
// the guarded set (no other team, no operator, the hourly cap, the mark, every session, the letter,
// the audit naming no actor). Proved by the account's own password it stays an own change.
func TestTeamOneChangeMasterGuarded(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ids := seedTeamOneChange(t, st)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	untouched := func(name string) {
		t.Helper()
		if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_hash = ? AND credential_gen = 0
 AND password_set_team IS NULL AND password_set_at IS NULL`, ids[name], "h-"+name); n != 1 {
			t.Fatalf("%s changed by a refused master set", name)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND revoked_at IS NULL`, sid("t"+name)); n != 1 {
			t.Fatalf("%s: session ended by a refused master set", name)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'member_password_set'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.target_user')) = ?`, fmt.Sprint(ids[name])); n != 0 {
			t.Fatalf("%s: %d audit rows of a refused master set", name, n)
		}
	}

	// In another team, or an operator: refused, nothing changes.
	for _, name := range []string{"twice", "op"} {
		if _, err := st.SetPasswordAndRevokeSessions(ctx, masterChange(name, tpw(1), now)); !errors.Is(err, platformstore.ErrMemberElsewhere) {
			t.Fatalf("master password on %s = %v, want ErrMemberElsewhere", name, err)
		}
		untouched(name)
	}
	// Their own password still changes theirs: the fence is for someone else's hand only.
	if c, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("twice", tpw(2), sameHash("h-twice"), now)); err != nil ||
		c.Master || c.Unmarked || c.Gen != 1 {
		t.Fatalf("own change of twice = %+v, %v", c, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team IS NULL AND password_set_at IS NULL`, ids["twice"]); n != 1 {
		t.Fatal("an own change left a mark")
	}

	// A plain team #1 person: set, marked by team #1 with no one named, every session ended, the
	// letter, the audit row saying the master password and naming no actor.
	c, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(3), now.Add(time.Minute)))
	if err != nil || !c.Master || c.Unmarked || c.Gen != 1 || len(c.SIDs) != 1 || c.SIDs[0] != sid("tplain") {
		t.Fatalf("master password on plain = %+v, %v", c, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_hash = ? AND password_set_team = 1
 AND password_set_by IS NULL AND password_set_at IS NOT NULL`, ids["plain"], tpw(3)); n != 1 {
		t.Fatal("master set: hash or mark missing")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, ids["plain"]); n != 0 {
		t.Fatalf("master set: %d live sessions", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'plain@x.io' AND template = 'password_set'`); n != 1 {
		t.Fatalf("master set: %d password_set letters", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 1 AND action = 'member_password_set'
 AND actor_user_id IS NULL AND ip = '203.0.113.7' AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.via')) = 'master_password'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.target_user')) = ?`, fmt.Sprint(ids["plain"])); n != 1 {
		t.Fatalf("master set: %d audit rows", n)
	}

	// An own change of an account with an email keeps the mark (the letter can reset it).
	if c, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("plain", tpw(4), sameHash(tpw(3)), now.Add(2*time.Minute))); err != nil ||
		c.Master || c.Unmarked {
		t.Fatalf("own change of plain = %+v, %v", c, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team = 1`, ids["plain"]); n != 1 {
		t.Fatal("an own change with an email lifted the mark")
	}

	// The hourly cap of sets on one person counts the master's.
	for i := 2; i <= platformstore.MemberPasswordPairCap; i++ {
		if _, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(10+i), now.Add(time.Duration(2+i)*time.Minute))); err != nil {
			t.Fatalf("master set %d: %v", i, err)
		}
	}
	if _, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(20), now.Add(10*time.Minute))); !errors.Is(err, platformstore.ErrMemberPasswordCap) {
		t.Fatalf("master set over the cap = %v, want ErrMemberPasswordCap", err)
	}

	// Neither password: nothing changes.
	if _, err := st.SetPasswordAndRevokeSessions(ctx, platformstore.TeamOneChange{Handle: "boss", Hash: tpw(30),
		Prove: func(string) platformstore.TeamOneProof { return platformstore.TeamOneProofNone }, Now: now}); !errors.Is(err, platformstore.ErrPasswordMismatch) {
		t.Fatalf("no proof = %v, want ErrPasswordMismatch", err)
	}
	untouched("boss")
}

// A marked team #1 account with no email changing its password through the old door with its own
// current password lifts the mark as the profile change does (one function, one transaction); the
// trail stays, so Google still waits for a reset by letter. The master password never lifts it.
func TestTeamOneOwnChangeLiftsMarkWithoutEmail(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ids := seedTeamOneChange(t, st)
	id := ids["nomail"]
	now := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	if _, err := st.ResetTeamOneByHandle(ctx, "nomail", tpw(1), platformstore.TeamOneSet{ActorHandle: "boss", IP: "203.0.113.7",
		Via: "accounts_reset"}, now); err != nil {
		t.Fatalf("set by boss: %v", err)
	}
	markedBy := func(by string) bool {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team = 1
 AND password_set_by `+by+` AND password_set_at IS NOT NULL`, id) == 1
	}
	trail := func() bool {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND password_set_team IS NULL
 AND password_set_at IS NOT NULL`, id) == 1
	}
	if !markedBy(fmt.Sprintf("= %d", ids["boss"])) {
		t.Fatal("the set by boss left no mark")
	}
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, ?, NULL, 'root')`, sid("tnm1"), id)

	c, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("nomail", tpw(2), sameHash(tpw(1)), now.Add(time.Minute)))
	if err != nil || c.Master || !c.Unmarked || len(c.SIDs) != 1 || c.SIDs[0] != sid("tnm1") {
		t.Fatalf("own change = %+v, %v", c, err)
	}
	if !trail() {
		t.Fatal("own change: the mark is not lifted, or the trail went with it")
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 1 AND action = 'password_change'
 AND actor_user_id = ? AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.mark_lifted')) = 'true'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.via')) = 'team_one_change'`, id); n != 1 {
		t.Fatalf("own change: %d lift audit rows", n)
	}
	// Google from a sign-in after the change: refused by the trail, nothing written.
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, ?, NULL, 'root')`, sid("tnm2"), id)
	google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-nomail", Email: "nomail.own@gmail.com",
		EmailVerified: true, EmailAuthoritative: true}
	if err := st.CompleteGoogleLink(ctx, id, sid("tnm2"), google, now.Add(90*time.Second), now.Add(100*time.Second)); !errors.Is(err, platformstore.ErrResetPasswordFirst) {
		t.Fatalf("Google link after the lift = %v, want ErrResetPasswordFirst", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ?`, id); n != 0 {
		t.Fatalf("identities after the refused link = %d", n)
	}
	// Nothing left to lift: a second own change lifts nothing and writes no lift row.
	if c, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("nomail", tpw(3), sameHash(tpw(2)), now.Add(2*time.Minute))); err != nil ||
		c.Unmarked || !trail() {
		t.Fatalf("second own change = %+v, %v; trail %v", c, err, trail())
	}

	// The master password marks it again and never lifts.
	if c, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("nomail", tpw(4), now.Add(3*time.Minute))); err != nil ||
		!c.Master || c.Unmarked {
		t.Fatalf("master set = %+v, %v", c, err)
	}
	if !markedBy("IS NULL") {
		t.Fatal("the master set left no mark")
	}
	if c, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("nomail", tpw(5), now.Add(4*time.Minute))); err != nil ||
		!c.Master || c.Unmarked || !markedBy("IS NULL") {
		t.Fatalf("second master set = %+v, %v; marked %v", c, err, markedBy("IS NULL"))
	}
	// A wrong current password: refused, the mark stays.
	if _, err := st.SetPasswordAndRevokeSessions(ctx, teamOneChange("nomail", tpw(6), sameHash(tpw(1)), now.Add(5*time.Minute))); !errors.Is(err, platformstore.ErrPasswordMismatch) ||
		!markedBy("IS NULL") {
		t.Fatalf("wrong current password = %v; marked %v", err, markedBy("IS NULL"))
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_audit WHERE action = 'password_change' AND actor_user_id = ?`, id); n != 1 {
		t.Fatalf("lift audit rows = %d, want the first lift only", n)
	}
}

// Reset letters are counted apart from every other letter: a stranger team inviting a marked
// person's address three times leaves both the person's own «forgot password» and the owner's reset
// a letter to send. The other letters still count the resets.
func TestResetLettersApartFromInvites(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now, _ := seedSetTeam(t, st)
	const (
		perAddress = 3 // platformauth.MaxLettersPerEmailHr
		byOwner    = 2 // platformauth.MaxOwnerResetLettersHr
	)
	if _, err := setByAlfa(st, 106, tpw(1), now.Add(time.Minute)); err != nil {
		t.Fatalf("set: %v", err)
	}
	invite := func(i int) error {
		_, err := st.UpsertInvite(ctx, platformstore.InviteParams{
			TeamID: 2, Email: "new@x.io", Role: "member", Permissions: []byte(`[]`), TokenHash: hex64(byte('a' + i)),
			ExpiresAt: now.Add(2 * time.Hour), Actor: platformstore.Actor{UserID: 101}, Now: now.Add(time.Duration(2+i) * time.Minute),
			MaxPerHour: perAddress, Letter: platformstore.Letter{To: "new@x.io", Template: "invite"},
		})
		return err
	}
	for i := 0; i < perAddress; i++ {
		if err := invite(i); err != nil {
			t.Fatalf("invite %d: %v", i, err)
		}
	}
	if err := invite(perAddress); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("invite over the address cap = %v, want ErrLetterCap", err)
	}
	letter := func(h byte) platformstore.MakeLetter {
		return func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "reset", TokenHash: hex64(h), CodeHash: hex64(h - 32), ExpiresAt: now.Add(2 * time.Hour)},
				platformstore.Letter{Template: "reset", Link: "https://beta.example/reset#token=x", Code: "123456"}, nil
		}
	}
	ownerReset := func(h byte, at time.Time) error {
		_, err := st.SendMemberReset(ctx, platformstore.MemberPasswordParams{TeamID: 5, UserID: 104,
			Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: byOwner, IP: "203.0.113.9", Letter: letter(h)})
		return err
	}
	forgot := func(h byte, at time.Time) bool {
		t.Helper()
		sent, err := st.RequestPasswordReset(ctx, "new@x.io", at, perAddress, letter(h))
		if err != nil {
			t.Fatalf("forgot password: %v", err)
		}
		return sent
	}
	resets := func() int {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'new@x.io' AND template = 'reset'`)
	}

	if err := ownerReset('p', now.Add(10*time.Minute)); err != nil {
		t.Fatalf("owner reset after three invites: %v", err)
	}
	if !forgot('q', now.Add(11*time.Minute)) || resets() != 2 {
		t.Fatalf("forgot password after three invites: %d reset letters", resets())
	}
	// The owner never takes the last reset place; the person's own request does.
	if err := ownerReset('r', now.Add(12*time.Minute)); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("owner reset over its cap = %v, want ErrLetterCap", err)
	}
	if !forgot('s', now.Add(13*time.Minute)) || resets() != 3 {
		t.Fatalf("forgot password in the last place: %d reset letters", resets())
	}
	if forgot('t', now.Add(14*time.Minute)) || resets() != 3 {
		t.Fatalf("forgot password over the cap went: %d reset letters", resets())
	}
}
