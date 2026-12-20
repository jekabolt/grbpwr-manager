package platformauth

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// Operator entry end to end: an "op." code from the console becomes a team token with the op claim
// on the team host; a member's code path is untouched, the code is single use, a non-operator's
// code is refused.
func TestOperatorEntryExchange(t *testing.T) {
	f := newFlow(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES
 (501, 'op@x.io', 'opx', 'h', 'active', 1), (502, 'ann@x.io', 'annx', 'h', 'active', 0)`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (50, 'opteam', 'Op Team', 'lkb_t_opteam01', 'active')`,
	} {
		if _, err := f.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	issue := func(uid int64) string {
		t.Helper()
		code, hash, err := NewOperatorCode()
		if err != nil || !strings.HasPrefix(code, OperatorCodePrefix) {
			t.Fatalf("code %q %v", code, err)
		}
		root := fmt.Sprintf("sroot%027d", uid)
		if _, err := f.st.DB().Exec(`INSERT IGNORE INTO user_session (sid, user_id, team_id, aud, cred_gen) VALUES (?, ?, NULL, 'console', 0)`, root, uid); err != nil {
			t.Fatal(err)
		}
		if err := f.st.IssueOperatorEntry(ctx, uid, root, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 50, TokenHash: hash, ExpiresAt: f.clock.Add(10 * time.Minute)}, f.clock); err != nil {
			t.Fatal(err)
		}
		return code
	}
	// The operator's code is bound to the console browser too. A malformed verifier is rejected at
	// the edge without touching the code; a well-formed wrong verifier reaches the store and spends it.
	other := strings.Repeat("o", 43)
	code := issue(501)
	for _, wrong := range []string{"", hsVerifier[:42], hsVerifier + "!"} {
		_, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: wrong})
		wantCode(t, err, codes.InvalidArgument, "operator code with verifier "+wrong)
	}
	wrong := issue(501)
	_, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: wrong, Verifier: other})
	wantCode(t, err, codes.InvalidArgument, "operator code with another browser's verifier")
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: wrong, Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "operator code spent by another browser")

	ex, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.VerifyTeamToken(f.svc.d.JWT, ex.GetToken(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Operator || !c.Super || c.Handle != OperatorActor || c.UserID != 501 || c.TeamID != 50 || c.Audience != jwt.AudTeam || c.SessionID == "" {
		t.Fatalf("claims %+v", c)
	}
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "operator code reused")
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "operator code already spent through the old RPC")
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: issue(502), Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "non-operator's op code")
	// No hand-off is stored without a challenge, and one left from before (code_hash NULL) is never
	// spent, whatever the verifier.
	legacy, lhash, err := NewOperatorCode()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.IssueOperatorEntry(ctx, 501, fmt.Sprintf("sroot%027d", 501), platformstore.NewToken{TeamID: 50, TokenHash: lhash, ExpiresAt: f.clock.Add(10 * time.Minute)}, f.clock); err == nil {
		t.Fatal("a hand-off without a challenge was stored")
	}
	if _, err := f.st.DB().Exec(`INSERT INTO email_token (user_id, team_id, purpose, token_hash, expires_at, created_at)
VALUES (501, 50, 'handoff', ?, ?, ?)`, lhash, f.clock.Add(10*time.Minute), f.clock); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{hsVerifier, other} {
		_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: legacy, Verifier: v})
		wantCode(t, err, codes.InvalidArgument, "an operator code without a challenge")
	}
	var n int
	if err := f.st.DB().Get(&n, `SELECT COUNT(*) FROM platform_audit WHERE action = 'operator_signin' AND team_id = 50`); err != nil || n != 1 {
		t.Fatalf("operator_signin audit %d %v", n, err)
	}
}

// The console session lasts TeamTTL from its opening and is never renewed: an operator's token
// minted from a code issued in its last minutes lives only until the console ends, and a code
// exchanged after that opens nothing.
func TestOperatorTokenNeverOutlivesItsConsole(t *testing.T) {
	f := newFlow(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES (511, 'op2@x.io', 'opy', 'h', 'active', 1)`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (51, 'opteam2', 'Op Team 2', 'lkb_t_opteam02', 'active')`,
	} {
		if _, err := f.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	console := fmt.Sprintf("sroot%027d", 511)
	opened := f.clock.Add(-55 * time.Minute) // TeamTTL is an hour: five minutes left
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen, created_at, last_seen_at) VALUES (?, 511, NULL, 'console', 0, ?, ?)`,
		console, opened, opened); err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		t.Helper()
		code, hash, err := NewOperatorCode()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.IssueOperatorEntry(ctx, 511, console, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 51, TokenHash: hash, ExpiresAt: f.clock.Add(10 * time.Minute)}, f.clock); err != nil {
			t.Fatal(err)
		}
		return code
	}
	late := issue()
	ex, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.2", "opteam2"), &auth.ExchangeOperatorEntryRequest{Code: issue(), Verifier: hsVerifier})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.tokenExp(ex.GetToken()), opened.Add(f.svc.d.TeamTTL); got.After(want) {
		t.Fatalf("operator token ends %v, after its console (%v)", got, want)
	}
	f.clock = f.clock.Add(6 * time.Minute)
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.2", "opteam2"), &auth.ExchangeOperatorEntryRequest{Code: late, Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "operator code after its console ended")
}

// What is left of a head is rounded down to the second: a token never ends after its head, and
// under a second left the exchange is refused as for an ended head, its new session closed.
func TestOperatorTTLRoundsDownAndRefusesAtZero(t *testing.T) {
	f := newFlow(t)
	ctx := context.Background()
	opened := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	deadline := opened.Add(f.svc.d.TeamTTL)
	for _, c := range []struct {
		left time.Duration
		want time.Duration
		ok   bool
	}{
		{1500 * time.Millisecond, 1500 * time.Millisecond, true},
		{time.Second, time.Second, true},
		{999 * time.Millisecond, 0, false},
		{0, 0, false},
		{-time.Second, 0, false},
	} {
		now := deadline.Add(-c.left)
		got := f.svc.operatorTokenTTL(opened, now)
		ok := got >= time.Second
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf("%v left: ttl %v ok %v, want %v %v", c.left, got, ok, c.want, c.ok)
		}
		if ok && now.Add(got).Unix() > deadline.Unix() {
			t.Fatalf("%v left: token ends %v, after its head %v", c.left, now.Add(got), deadline)
		}
	}

	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES (512, 'op3@x.io', 'opz', 'h', 'active', 1)`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (52, 'opteam3', 'Op Team 3', 'lkb_t_opteam03', 'active')`,
	} {
		if _, err := f.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	console := fmt.Sprintf("sroot%027d", 512)
	opened = f.clock.Add(-55 * time.Minute)
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen, created_at, last_seen_at) VALUES (?, 512, NULL, 'console', 0, ?, ?)`,
		console, opened, opened); err != nil {
		t.Fatal(err)
	}
	code, hash, err := NewOperatorCode()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.IssueOperatorEntry(ctx, 512, console, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 52, TokenHash: hash, ExpiresAt: f.clock.Add(10 * time.Minute)}, f.clock); err != nil {
		t.Fatal(err)
	}
	// the console is still live by the store (400 ms left), but no whole second is
	f.clock = opened.Add(f.svc.d.TeamTTL - 400*time.Millisecond)
	_, err = f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.3", "opteam3"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "operator code with under a second of its console left")
	var open int
	if err := f.st.DB().Get(&open, `SELECT COUNT(*) FROM user_session WHERE user_id = 512 AND team_id = 52 AND revoked_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Fatalf("%d sessions left open after the refusal", open)
	}
}

func TestOperatorEntryOneSpendAcrossCalls(t *testing.T) {
	f, _ := operatorEntryFlow(t)
	code := f.issueEntry()
	ctx := ctxFrom("10.0.9.4", "opteam")
	if err := f.st.SetTeamReadOnly(ctx, 50, true); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		_, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
		done <- err
	}()
	go func() {
		<-start
		_, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
		done <- err
	}()
	close(start)
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatalf("want exactly one success, got %v and %v", a, b)
	}
	if a == nil {
		a = b
	}
	wantStatus(t, a, codes.InvalidArgument, "invalid or expired code", "concurrent second use")
	if f.count(`SELECT COUNT(*) FROM user_session WHERE user_id = 701 AND aud = 'team' AND team_id = 50`) != 1 {
		t.Fatal("expected exactly one team session")
	}
}

func TestExchangeOperatorEntryRejectsOtherCodes(t *testing.T) {
	f := newFlow(t)
	seedProfiles(t, f)
	member, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	entryExec(t, f, "INSERT INTO email_token(user_id,team_id,purpose,token_hash,code_hash,parent_sid,expires_at) VALUES (301,30,'handoff',?,?,?,?)", hash, hsChallenge, profAnnaRootSID, f.clock.Add(time.Hour))
	provider, err := f.svc.IssueSignInCode(context.Background(), 301, 30, hsChallenge)
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxFrom("10.0.9.2", "prof-alpha")
	for kind, raw := range map[string]string{"member": member, "provider": provider} {
		for _, code := range []string{raw, OperatorCodePrefix + raw} {
			_, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
			wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", kind)
		}
		if f.count(`SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, HashToken(raw)) != 1 {
			t.Fatalf("%s code was spent", kind)
		}
	}
}
