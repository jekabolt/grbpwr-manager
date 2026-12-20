package platformauth

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// My profile (accounts-flow P): an account without an email adds one by a code, refuses to delete
// until it has one, and a password change answers same_password and sends a «password changed»
// letter.

const profBorisRootSID = "profborisroot0000000000000000000"

var ctx0 = context.Background()

// emaillessBoris takes account 302's email away and gives it anna's password (profPassword).
func (f *flow) emaillessBoris() {
	f.t.Helper()
	if _, err := f.st.DB().Exec(`UPDATE platform_user u JOIN (SELECT password_hash h FROM platform_user WHERE id = 301) a
SET u.email = NULL, u.email_verified_at = NULL, u.password_hash = a.h WHERE u.id = 302`); err != nil {
		f.t.Fatal(err)
	}
}

// letterPayload is the newest outbox letter of template to the address: its code and link.
func (f *flow) letterPayload(to, template string) (code, link string, ok bool) {
	f.t.Helper()
	var raw []byte
	err := f.st.DB().Get(&raw, `SELECT payload FROM platform_email WHERE to_email = ? AND template = ? ORDER BY id DESC LIMIT 1`, to, template)
	if err != nil {
		return "", "", false
	}
	var p struct{ Code, Link string }
	if err := json.Unmarshal(raw, &p); err != nil {
		f.t.Fatal(err)
	}
	return p.Code, p.Link, true
}

func TestAddEmailFlow(t *testing.T) {
	f := newFlow(t)
	seedSecurity(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	boris := profToken(t, f, 302, "prof-boris", profBorisTeamSID, 30, false)
	f.emaillessBoris()
	// Boris on a second device: a root session of its own chain.
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud) VALUES (?, 302, NULL, 'root')`, profBorisRootSID); err != nil {
		t.Fatal(err)
	}
	borisPhone := profToken(t, f, 302, "prof-boris", profBorisRootSID, 0, false)
	// Boris is also a team #1 admin: his legacy grbpwr tokens carry this generation.
	if _, err := f.st.DB().Exec(`INSERT INTO team_member (team_id, user_id, role, status) VALUES (1, 302, 'member', 'active')`); err != nil {
		t.Fatal(err)
	}
	legacyGen, err := f.st.LegacyCredGen(ctx0, "prof-boris")
	if err != nil {
		t.Fatal(err)
	}
	add := func(tok, email, password string) error {
		_, err := f.svc.AddMyEmail(alpha, tok, &auth.AddMyEmailRequest{Email: email, CurrentPassword: password})
		return err
	}

	// An account with an email never adds one.
	wantKey(t, add(anna, "anna-two@x.test", profPassword), codes.FailedPrecondition, "email_set", "add on an account with an email")
	wantKey(t, add(boris, "not an address", profPassword), codes.InvalidArgument, "bad_email", "add a malformed address")

	// A session alone adds nothing (Codex #182 no. 1): the current password comes with it.
	wantKey(t, add(boris, "thief@x.test", ""), codes.InvalidArgument, "wrong_password", "add without the password")
	wantKey(t, add(boris, "thief@x.test", "not-the-password"), codes.InvalidArgument, "wrong_password", "add with a wrong password")
	if f.count(`SELECT COUNT(*) FROM platform_email WHERE template = 'email_add'`) != 0 {
		t.Fatal("a wrong password sent a letter")
	}

	// No email: delete is refused, no restore letter could reach the account.
	_, err = f.svc.DeleteMyAccount(alpha, boris, &auth.DeleteMyAccountRequest{ConfirmUsername: "@prof-boris"})
	wantKey(t, err, codes.FailedPrecondition, "email_required", "delete without an email")

	// Another account's address: {} and no letter.
	if err := add(boris, "prof-anna@x.test", profPassword); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT COUNT(*) FROM platform_email WHERE template = 'email_add'`) != 0 {
		t.Fatal("a letter went to another account's address")
	}

	// A free address: a code, and the account still has no email until it is typed.
	if err := add(boris, " Boris-New@X.test ", profPassword); err != nil {
		t.Fatal(err)
	}
	code, _, ok := f.letterPayload("boris-new@x.test", "email_add")
	if !ok || len(code) != 6 {
		t.Fatalf("add-email letter code %q, %v", code, ok)
	}
	if f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 302 AND email IS NULL`) != 1 {
		t.Fatal("the address was written before its code")
	}
	_, err = f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: wrong(code)})
	wantCode(t, err, codes.InvalidArgument, "wrong add-email code")
	_, err = f.svc.ConfirmMyEmail(alpha, anna, &auth.ConfirmMyEmailRequest{Code: code})
	wantKey(t, err, codes.FailedPrecondition, "email_set", "another account types the code")
	// The right code from the account's other device: it was asked for on this one only.
	_, err = f.svc.ConfirmMyEmail(alpha, borisPhone, &auth.ConfirmMyEmailRequest{Code: code})
	wantCode(t, err, codes.InvalidArgument, "the code typed on another device")
	if f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 302 AND email IS NULL`) != 1 {
		t.Fatal("another device's code wrote the address")
	}

	got, err := f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: code})
	if err != nil || got.GetProfile().GetEmail() != "boris-new@x.test" {
		t.Fatalf("confirm = %v, %v", got, err)
	}
	if f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 302 AND email = 'boris-new@x.test' AND email_verified_at IS NOT NULL`) != 1 {
		t.Fatal("the address is not the confirmed email")
	}
	// The address can reset the password now: every other device is signed out, this one stays.
	if f.revokedSIDs(profBorisRootSID) != 1 || f.revokedSIDs(profBorisTeamSID) != 0 {
		t.Fatal("confirm did not sign out the other device alone")
	}
	if _, err := f.svc.GetMyProfile(alpha, boris, &auth.GetMyProfileRequest{}); err != nil {
		t.Fatalf("the confirming device was signed out: %v", err)
	}
	// Codex #182 pass 2, no. 4: a legacy team #1 token of the old generation no longer matches (the
	// edge refuses cg != LegacyCredGen), and the edge dropped its cached generation of the handle.
	if g, err := f.st.LegacyCredGen(ctx0, "prof-boris"); err != nil || g == legacyGen {
		t.Fatalf("legacy generation after confirm = %d (was %d), %v", g, legacyGen, err)
	}
	f.teams.mu.Lock()
	dropped := f.teams.dropped["prof-boris"]
	f.teams.mu.Unlock()
	if len(dropped) != 1 || dropped[0] != profBorisRootSID {
		t.Fatalf("edge drop for the handle = %v", dropped)
	}
	_, err = f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: code})
	wantKey(t, err, codes.FailedPrecondition, "email_set", "the code a second time")
	wantKey(t, add(boris, "boris-third@x.test", profPassword), codes.FailedPrecondition, "email_set", "add after the email is set")
}

// TestAddEmailNeedsPassword: an account with no email and no password sets a password first.
func TestAddEmailNeedsPassword(t *testing.T) {
	f := newFlow(t)
	seedSecurity(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	boris := profToken(t, f, 302, "prof-boris", profBorisTeamSID, 30, false)
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET email = NULL, email_verified_at = NULL WHERE id = 302`); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "boris-new@x.test"})
	wantKey(t, err, codes.FailedPrecondition, "password_required", "add on an account without a password")
	if f.count(`SELECT COUNT(*) FROM platform_email WHERE template = 'email_add'`) != 0 {
		t.Fatal("a passwordless account sent a letter")
	}
}

func TestAddEmailTakenMeanwhile(t *testing.T) {
	f := newFlow(t)
	seedSecurity(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	boris := profToken(t, f, 302, "prof-boris", profBorisTeamSID, 30, false)
	f.emaillessBoris()
	if _, err := f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "shared@x.test", CurrentPassword: profPassword}); err != nil {
		t.Fatal(err)
	}
	code, _, ok := f.letterPayload("shared@x.test", "email_add")
	if !ok {
		t.Fatal("no add-email letter")
	}
	// Another account takes the address before the code is typed.
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET email = 'shared@x.test' WHERE id = 301`); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: code})
	wantKey(t, err, codes.AlreadyExists, "email_taken", "the address was taken meanwhile")
	if f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 302 AND email IS NULL`) != 1 {
		t.Fatal("a taken address was written")
	}
}

func TestPasswordSameAndLetter(t *testing.T) {
	f := newFlow(t)
	seedSecurity(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)

	_, err := f.svc.ChangeMyPassword(alpha, anna, &auth.ChangeMyPasswordRequest{CurrentPassword: profPassword, NewPassword: profPassword})
	wantKey(t, err, codes.InvalidArgument, "same_password", "new password equal to the current one")
	if _, _, ok := f.letterPayload("prof-anna@x.test", "password_changed"); ok {
		t.Fatal("a refused change sent the letter")
	}
	if _, err := f.svc.ChangeMyPassword(alpha, anna, &auth.ChangeMyPasswordRequest{CurrentPassword: profPassword, NewPassword: secNewPassword}); err != nil {
		t.Fatal(err)
	}
	_, link, ok := f.letterPayload("prof-anna@x.test", "password_changed")
	if !ok || link != "https://beta.lekalo.studio/reset#email=prof-anna%40x.test" {
		t.Fatalf("password changed letter link %q, %v", link, ok)
	}
}

func TestEnterWorkspaceAfterAddingFirstEmail(t *testing.T) {
	f, root := newEntryFlow(t)
	ctx := ctxFrom(entryIP, "")
	entryExec(t, f, "UPDATE platform_user SET email=NULL,email_verified_at=NULL WHERE id=301")
	entryExec(t, f, "INSERT INTO user_session (sid,user_id,aud,created_at,cred_gen) VALUES (?,301,'root',?,0)", secLaptopSID, f.clock)
	other := profToken(t, f, 301, "prof-anna", secLaptopSID, 0, false)
	const addr = "first-address@x.test"
	if _, err := f.svc.AddMyEmail(ctx, root, &auth.AddMyEmailRequest{Email: addr, CurrentPassword: profPassword}); err != nil {
		t.Fatal(err)
	}
	code, _, ok := f.letterPayload(addr, "email_add")
	if !ok {
		t.Fatal("missing confirmation")
	}
	if _, err := f.svc.ConfirmMyEmail(ctx, root, &auth.ConfirmMyEmailRequest{Code: code}); err != nil {
		t.Fatal(err)
	}
	if _, err := enterAt(f, root, entryIP, "prof-alpha"); err != nil {
		t.Fatalf("confirming device: %v", err)
	}
	_, err := enterAt(f, other, entryIP, "prof-alpha")
	wantCode(t, err, codes.Unauthenticated, "other device")
}
