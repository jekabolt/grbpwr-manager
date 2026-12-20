package platformauth

import (
	"context"
	"errors"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A listed operator whose password a team owner set (the mark) is held back from operator and
// reaches the console on no path — sign-in answers reset_password_first, the store opens no console
// session, second step or operator hand-off even with the flag set by hand — until a reset by letter
// clears the mark; that reset makes it an operator at once and the console takes the new password.
func TestMarkedOperatorHeldFromConsole(t *testing.T) {
	f := newFlow(t)
	const op, setPW, ownPW = "delivered+b3op@resend.dev", "Owner-Set-Pass-4410", "Op-Own-Pass-4411"
	ctx := ctxFrom("10.6.0.1", "")
	hash, err := f.svc.d.Hasher.HashPassword(setPW)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator, email_verified_at,
  password_set_team, password_set_by, password_set_at)
VALUES (702, ?, 'op-marked', ?, 'active', 0, UTC_TIMESTAMP(3), 5, 9, UTC_TIMESTAMP(3))`, op, hash); err != nil {
		t.Fatal(err)
	}
	type row struct {
		Op   bool  `db:"is_operator"`
		Mark bool  `db:"marked"`
		Gen  int64 `db:"credential_gen"`
	}
	state := func() row {
		t.Helper()
		var r row
		if err := f.st.DB().Get(&r, `SELECT is_operator, password_set_team IS NOT NULL AS marked, credential_gen
FROM platform_user WHERE id = 702`); err != nil {
			t.Fatal(err)
		}
		return r
	}
	consoleSessions := func() int {
		t.Helper()
		var n int
		if err := f.st.DB().Get(&n, `SELECT COUNT(*) FROM user_session WHERE user_id = 702 AND aud = 'console'`); err != nil {
			t.Fatal(err)
		}
		return n
	}
	console := func(pw string) (*auth.SignInResponse, error) {
		return f.svc.SignIn(ctxFrom("10.6.0.2", ""), &auth.SignInRequest{Login: op, Password: pw, Target: auth.SignInTarget_SIGN_IN_TARGET_CONSOLE})
	}
	wantResetFirst := func(err error, what string) {
		t.Helper()
		wantCode(t, err, codes.FailedPrecondition, what)
		if m := status.Convert(err).Message(); m != "reset_password_first" {
			t.Fatalf("%s: message %q", what, m)
		}
	}

	// The boot sync holds the marked account back; every other run keeps it held.
	for range 2 {
		if err := f.svc.SyncOperators(ctx); err != nil {
			t.Fatal(err)
		}
		if s := state(); s.Op || !s.Mark {
			t.Fatalf("after the sync = %+v, want a held, marked account", s)
		}
	}
	_, err = console(setPW)
	wantResetFirst(err, "console sign-in while marked")

	// The flag set by hand (a stale row, a race with the sync): sign-in still refuses, and the store
	// refuses a console session, a second step and an operator hand-off to the marked account.
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET is_operator = 1 WHERE id = 702`); err != nil {
		t.Fatal(err)
	}
	_, err = console(setPW)
	wantResetFirst(err, "console sign-in of a marked operator")
	f.svc.d.Config.OperatorSecondStep = "on"
	_, err = console(setPW)
	wantResetFirst(err, "console sign-in with the second step on")
	f.svc.d.Config.OperatorSecondStep = ""
	gen := state().Gen
	if err := f.st.CreateSession(context.Background(), "sid-marked-console", 702, 0, platformstore.SessionConsole, gen, f.clock); !errors.Is(err, platformstore.ErrCredentialsChanged) {
		t.Fatalf("store console session for a marked operator: %v", err)
	}
	if _, err := f.st.StartOperatorSecondStep(context.Background(), platformstore.StartSecondStep{UserID: 702, CredGen: gen,
		TicketHash: HashToken("marked-ticket"), Now: f.clock}, SecondStepPolicy); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("second step for a marked operator: %v", err)
	}
	if n := consoleSessions(); n != 0 {
		t.Fatalf("a marked operator has %d console sessions", n)
	}
	// The sync takes the hand-set flag back.
	if err := f.svc.SyncOperators(ctx); err != nil {
		t.Fatal(err)
	}
	if s := state(); s.Op {
		t.Fatal("the sync left a marked account an operator")
	}

	// A reset by letter clears the mark and makes the listed account an operator now, not at boot.
	rctx := ctxFrom("10.6.0.3", "")
	if _, err := f.svc.RequestPasswordReset(rctx, &auth.RequestPasswordResetRequest{Email: op}); err != nil {
		t.Fatal(err)
	}
	_, _, link := f.lastLetter(op)
	if _, err := f.svc.ResetPassword(rctx, &auth.ResetPasswordRequest{Token: link, NewPassword: ownPW}); err != nil {
		t.Fatalf("reset by letter: %v", err)
	}
	if s := state(); !s.Op || s.Mark {
		t.Fatalf("after the reset = %+v, want an unmarked operator", s)
	}
	_, err = console(setPW)
	wantCode(t, err, codes.Unauthenticated, "the owner's password after the reset")
	si, err := console(ownPW)
	if err != nil || si.GetToken() == "" {
		t.Fatalf("console sign-in after the reset = %v, %v", si, err)
	}
	if n := consoleSessions(); n != 1 {
		t.Fatalf("console sessions after the reset = %d", n)
	}
	// The next boot keeps it an operator.
	if err := f.svc.SyncOperators(ctx); err != nil {
		t.Fatal(err)
	}
	if s := state(); !s.Op {
		t.Fatal("the sync after the reset dropped the operator")
	}
}

// A code already issued when a team owner sets the password must fail even
// while the operator flag and the console session are still present.
func TestOperatorEntryRefusesMarkedOperator(t *testing.T) {
	f, _ := operatorEntryFlow(t)
	code := f.issueEntry()
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET password_set_team = 50, password_set_by = 9,
password_set_at = ? WHERE id = 701`, f.clock); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.3", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "marked operator")
	if f.count(`SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, HashToken(code)) != 0 {
		t.Fatal("marked operator's code survived the refusal")
	}
}
