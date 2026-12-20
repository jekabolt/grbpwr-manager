package platformauth

import (
	"encoding/json"
	"testing"

	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// My profile (accounts-flow P): an account without an email adds one by a code, refuses to delete
// until it has one, and a password change answers same_password and sends a «password changed»
// letter.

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
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET email = NULL, email_verified_at = NULL WHERE id = 302`); err != nil {
		t.Fatal(err)
	}

	// An account with an email never adds one.
	_, err := f.svc.AddMyEmail(alpha, anna, &auth.AddMyEmailRequest{Email: "anna-two@x.test"})
	wantKey(t, err, codes.FailedPrecondition, "email_set", "add on an account with an email")
	_, err = f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "not an address"})
	wantKey(t, err, codes.InvalidArgument, "bad_email", "add a malformed address")

	// No email: delete is refused, no restore letter could reach the account.
	_, err = f.svc.DeleteMyAccount(alpha, boris, &auth.DeleteMyAccountRequest{ConfirmUsername: "@prof-boris"})
	wantKey(t, err, codes.FailedPrecondition, "email_required", "delete without an email")

	// Another account's address: {} and no letter.
	if _, err := f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "prof-anna@x.test"}); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT COUNT(*) FROM platform_email WHERE template = 'email_add'`) != 0 {
		t.Fatal("a letter went to another account's address")
	}

	// A free address: a code, and the account still has no email until it is typed.
	if _, err := f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: " Boris-New@X.test "}); err != nil {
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

	got, err := f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: code})
	if err != nil || got.GetProfile().GetEmail() != "boris-new@x.test" {
		t.Fatalf("confirm = %v, %v", got, err)
	}
	if f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 302 AND email = 'boris-new@x.test' AND email_verified_at IS NOT NULL`) != 1 {
		t.Fatal("the address is not the confirmed email")
	}
	_, err = f.svc.ConfirmMyEmail(alpha, boris, &auth.ConfirmMyEmailRequest{Code: code})
	wantKey(t, err, codes.FailedPrecondition, "email_set", "the code a second time")
	_, err = f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "boris-third@x.test"})
	wantKey(t, err, codes.FailedPrecondition, "email_set", "add after the email is set")
}

func TestAddEmailTakenMeanwhile(t *testing.T) {
	f := newFlow(t)
	seedSecurity(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	boris := profToken(t, f, 302, "prof-boris", profBorisTeamSID, 30, false)
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET email = NULL WHERE id = 302`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AddMyEmail(alpha, boris, &auth.AddMyEmailRequest{Email: "shared@x.test"}); err != nil {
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
