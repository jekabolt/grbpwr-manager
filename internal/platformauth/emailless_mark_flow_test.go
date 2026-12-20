package platformauth

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// An account with no email has no letter to reset by (the orchestrator's decision of 19.12, S2):
// its team's owner sets its password, the mark keeps it from a team of its own; removed from the
// team, it changes the password in its profile — a wrong current password changes nothing, the
// right one lifts the mark in the same commit and ends every other device though the request did
// not ask — and then creates a team of its own. The owner's password no longer signs in. Google
// stays closed: the trail of the set outlives the lift, and the link answers reset_password_first.
func TestEmaillessOwnChangeLiftsMark(t *testing.T) {
	f := newFlow(t)
	seedProfiles(t, f) // anna 301 a member of team 30, boris 302 its owner
	const setPW, ownPW = "Owner-Set-Pass-5510", "Anna-Own-Pass-5511"
	bg := context.Background()
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET email = NULL WHERE id = 301`); err != nil {
		t.Fatal(err)
	}
	marked := func() bool {
		return f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 301 AND password_set_team = 30 AND password_set_by = 302`) == 1
	}

	// The owner sets the password: no letter (no address), every session of the account ends.
	hash, err := f.svc.d.Hasher.HashPassword(setPW)
	if err != nil {
		t.Fatal(err)
	}
	letters := f.count(`SELECT COUNT(*) FROM platform_email`)
	if _, err := f.st.SetMemberPassword(bg, platformstore.MemberPasswordParams{TeamID: 30, UserID: 301,
		Actor: platformstore.Actor{UserID: 302}, Now: f.clock, Hash: hash, From: "prof-boris",
		Link: "https://prof-alpha.beta.lekalo.studio/", IP: "10.9.4.1"}); err != nil {
		t.Fatalf("owner set: %v", err)
	}
	if !marked() || f.count(`SELECT COUNT(*) FROM platform_email`) != letters {
		t.Fatalf("after the set: marked %v, letters %d → %d", marked(), letters, f.count(`SELECT COUNT(*) FROM platform_email`))
	}
	// Removed from the team.
	if _, err := f.st.DB().Exec(`UPDATE team_member SET status = 'removed' WHERE team_id = 30 AND user_id = 301`); err != nil {
		t.Fatal(err)
	}

	// Signed in with the set password on two devices.
	signIn := func(ip, pw string) (*auth.SignInResponse, error) {
		return f.svc.SignIn(ctxFrom(ip, ""), &auth.SignInRequest{Login: "prof-anna", Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_ROOT})
	}
	here, err := signIn("10.9.4.2", setPW)
	if err != nil || here.GetToken() == "" {
		t.Fatalf("sign-in with the set password = %v, %v", here, err)
	}
	other, err := signIn("10.9.4.3", setPW)
	if err != nil || other.GetToken() == "" {
		t.Fatalf("second device = %v, %v", other, err)
	}
	ctx := ctxFrom("10.9.4.2", "")
	root := here.GetToken()
	newTeamReq := &auth.CreateTeamRequest{TeamName: "Anna Studio", TeamSlug: "anna-own", TermsAccepted: true}
	_, err = f.svc.CreateTeam(ctx, root, newTeamReq)
	wantKey(t, err, codes.FailedPrecondition, "reset_password_first", "own team while marked")

	// A wrong current password: refused, the mark stays.
	_, err = f.svc.ChangeMyPassword(ctx, root, &auth.ChangeMyPasswordRequest{CurrentPassword: "not-the-set-password", NewPassword: ownPW})
	wantKey(t, err, codes.InvalidArgument, "wrong_password", "wrong current password")
	if !marked() {
		t.Fatal("a refused change lifted the mark")
	}

	// The right one: the mark goes, the other device ends unasked, this one stays signed in.
	cp, err := f.svc.ChangeMyPassword(ctx, root, &auth.ChangeMyPasswordRequest{CurrentPassword: setPW, NewPassword: ownPW})
	if err != nil || cp.GetSignedOut() != 1 {
		t.Fatalf("own change = %v, %v", cp, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 301 AND password_set_team IS NULL AND password_set_by = 302
 AND password_set_at IS NOT NULL`); n != 1 {
		t.Fatalf("after the own change the mark must go and its trail stay: %d", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM user_session WHERE user_id = 301 AND aud = 'root' AND revoked_at IS NULL`); n != 1 {
		t.Fatalf("live root sessions after the change = %d, want this device only", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'password_change'
 AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.mark_lifted')) = 'true'`); n != 1 {
		t.Fatalf("password_change audits with the lift = %d", n)
	}

	// Google from this device: refused with the marked account's key, nothing written.
	var linkSID string
	if err := f.st.DB().Get(&linkSID, `SELECT sid FROM user_session WHERE user_id = 301 AND aud = 'root' AND revoked_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-anna-301",
		Email: "anna.elsewhere@gmail.com", EmailVerified: true, EmailAuthoritative: true}
	if key := f.svc.CompleteGoogleLink(bg, 301, linkSID, f.clock.Add(time.Second), google); key != KeyResetPasswordFirst {
		t.Fatalf("Google link after the lift = %q, want %q", key, KeyResetPasswordFirst)
	}
	if n := f.count(`SELECT COUNT(*) FROM platform_identity WHERE user_id = 301`); n != 0 {
		t.Fatalf("identities after the refused link = %d", n)
	}

	// Its own team now; the owner's password no longer signs in.
	ct, err := f.svc.CreateTeam(ctx, root, newTeamReq)
	if err != nil || ct.GetTeam().GetSlug() != "anna-own" || ct.GetTeam().GetRole() != "owner" {
		t.Fatalf("own team after the change = %v, %v", ct, err)
	}
	_, err = signIn("10.9.4.4", setPW)
	wantCode(t, err, codes.Unauthenticated, "the owner's password after the change")
	if si, err := signIn("10.9.4.4", ownPW); err != nil || si.GetToken() == "" {
		t.Fatalf("sign-in with the own password = %v, %v", si, err)
	}
}

// An account with no email is never an operator: SyncOperators sets is_operator only on a listed
// address (email IS NOT NULL AND email IN …) and PromoteListedOperator only on the account with
// that address. A flag set by hand goes at the next sync, the listed address gets an account of its
// own — marked or not.
func TestEmaillessAccountNeverOperator(t *testing.T) {
	f := newFlow(t)
	const op = "delivered+b3op@resend.dev" // the flow's PLATFORM_OPERATOR_EMAILS
	ctx := ctxFrom("10.6.1.1", "")
	if _, err := f.st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator, email_verified_at)
VALUES (703, NULL, 'op-gone', '!x', 'active', 1, UTC_TIMESTAMP(3))`); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"not marked", "marked"} {
		if state == "marked" {
			if _, err := f.st.DB().Exec(`UPDATE platform_user SET is_operator = 1, password_set_team = 30, password_set_by = 302,
  password_set_at = UTC_TIMESTAMP(3) WHERE id = 703`); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.svc.SyncOperators(ctx); err != nil {
			t.Fatal(err)
		}
		if n := f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 703 AND is_operator = 0`); n != 1 {
			t.Fatalf("%s: the sync left the account without an email an operator", state)
		}
		if ok, err := f.st.PromoteListedOperator(context.Background(), 703, op); err != nil || ok {
			t.Fatalf("%s: promote = %v, %v", state, ok, err)
		}
		if n := f.count(`SELECT COUNT(*) FROM platform_user WHERE id = 703 AND is_operator = 0`); n != 1 {
			t.Fatalf("%s: promote made the account without an email an operator", state)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM platform_user WHERE email = ? AND is_operator = 1 AND id <> 703`, op); n != 1 {
		t.Fatalf("operator accounts of the listed address = %d, want 1 of its own", n)
	}
}
