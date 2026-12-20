package platformauth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/ratelimit"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

func TestOperatorEntryCodeLimit(t *testing.T) {
	s := &Service{
		codeIP:          ratelimit.NewLimiter(time.Hour, 1),
		operatorEntryIP: ratelimit.NewLimiter(time.Hour, 1),
	}
	t.Cleanup(s.codeIP.Stop)
	t.Cleanup(s.operatorEntryIP.Stop)
	code, hash, err := NewOperatorCode()
	if err != nil || hash != HashToken(code) || hash == HashToken(strings.TrimPrefix(code, OperatorCodePrefix)) {
		t.Fatalf("operator code must include its prefix in the hash: %v", err)
	}
	ctx := ctxFrom("10.0.9.4", "opteam")
	_, err = s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "missing code")
	if s.operatorEntryIP.GetRemaining("10.0.9.4") != 1 || s.codeIP.GetRemaining("10.0.9.4") != 1 {
		t.Fatal("malformed input touched a limiter")
	}
	if !s.operatorEntryIP.Allow("10.0.9.4") {
		t.Fatal("could not fill the operator-entry bucket")
	}
	// A well-formed request over budget must stop before touching the store.
	_, err = s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "over budget")
	if s.codeIP.GetRemaining("10.0.9.4") != 1 {
		t.Fatal("operator entry spent from the shared code bucket")
	}
}

func TestOperatorEntryTTL(t *testing.T) {
	opened := time.Date(2026, 12, 20, 1, 0, 0, 500_000_000, time.UTC)
	s := &Service{d: Deps{TeamTTL: 2 * time.Hour}}
	if got := s.operatorTokenTTL(opened, opened); got != OperatorTTL {
		t.Fatalf("fresh console: got %v, want %v", got, OperatorTTL)
	}
	s.d.TeamTTL = 10 * time.Minute
	for _, age := range []time.Duration{0, 9 * time.Minute, 599 * time.Second, 600 * time.Second} {
		now := opened.Add(age)
		if end := now.Add(s.operatorTokenTTL(opened, now)); !end.Equal(opened.Add(10 * time.Minute).Truncate(time.Second)) {
			t.Fatalf("console age %v: token ends at %v", age, end)
		}
	}
}

// Use a real console login and the same challenge-bound issuance as EnterTeam.
func operatorEntryFlow(t *testing.T) (*flow, string) {
	t.Helper()
	f := newTotpFlow(t)
	f.svc.d.Config.OperatorSecondStep = ""
	si, err := f.svc.SignIn(ctxFrom("10.0.9.1", ""), &auth.SignInRequest{
		Login: totpOp, Password: totpOpPW, Target: auth.SignInTarget_SIGN_IN_TARGET_CONSOLE,
	})
	if err != nil || si.GetToken() == "" {
		t.Fatalf("console sign-in: %v", err)
	}
	return f, si.GetToken()
}

func TestExchangeOperatorEntry(t *testing.T) {
	f, console := operatorEntryFlow(t)
	seedProfiles(t, f)
	ctx := ctxFrom("10.0.9.1", "opteam")
	refuse := func(ctx context.Context, code, verifier, what string) {
		t.Helper()
		ex, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: verifier})
		wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", what)
		if ex != nil {
			t.Fatalf("%s returned a response", what)
		}
	}

	wrongTeam := f.issueEntry()
	refuse(ctxFrom("10.0.9.1", "other-team"), wrongTeam, hsVerifier, "wrong X-Team")
	refuse(ctx, wrongTeam, hsVerifier, "wrong X-Team spent the code")

	wrongVerifier := f.issueEntry()
	refuse(ctx, wrongVerifier, strings.Repeat("x", 43), "another browser")
	refuse(ctx, wrongVerifier, hsVerifier, "wrong verifier spent the code")

	if f.count(`SELECT COUNT(*) FROM user_session WHERE user_id = 701 AND aud = 'team'`) != 0 {
		t.Fatal("a refused exchange created a team session")
	}

	code := f.issueEntry()
	req := &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}
	f.clock = f.clock.Add(time.Minute)
	ex, err := f.svc.ExchangeOperatorEntry(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := jwt.VerifyTeamToken(f.svc.d.JWT, console, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := jwt.VerifyTeamToken(f.svc.d.JWT, ex.GetToken(), nil)
	if err != nil || c.UserID != 701 || c.TeamID != 50 || c.Audience != jwt.AudTeam || !c.Operator || !c.Super ||
		c.Handle != OperatorActor || c.SessionID == "" || !c.Expires.Equal(parent.Expires) {
		t.Fatalf("operator token claims %+v, %v", c, err)
	}
	if f.count(`SELECT COUNT(*) FROM user_session WHERE sid = ? AND parent_sid = ? AND revoked_at IS NULL`,
		c.SessionID, parent.SessionID) != 1 {
		t.Fatal("wrong console parent")
	}
	refuse(ctx, code, hsVerifier, "second use")
	if f.count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'operator_signin' AND team_id = 50`) != 1 {
		t.Fatal("expected one successful operator entry")
	}

	unused := f.issueEntry()
	if _, err := f.svc.SignOut(ctx, console, false); err != nil {
		t.Fatal(err)
	}
	f.wantSessionDead(ex.GetToken(), "console signed out")
	refuse(ctx, unused, hsVerifier, "console signed out before exchange")
}

func TestOperatorEntryRetryableWorkspaceState(t *testing.T) {
	t.Run("updating", func(t *testing.T) {
		f, _ := operatorEntryFlow(t)
		code := f.issueEntry()
		ctx := ctxFrom("10.0.9.5", "opteam")
		req := &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}
		f.behind[50] = true
		_, err := f.svc.ExchangeOperatorEntry(ctx, req)
		wantStatus(t, err, codes.Unavailable, "team is being updated", "updating workspace")
		if f.count(`SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, HashToken(code)) != 1 {
			t.Fatal("updating workspace spent the code")
		}
		delete(f.behind, 50)
		if ex, err := f.svc.ExchangeOperatorEntry(ctx, req); err != nil || ex.GetToken() == "" {
			t.Fatalf("retry after updating = %v, %v", ex, err)
		}
	})

	t.Run("not ready", func(t *testing.T) {
		f, _ := operatorEntryFlow(t)
		code := f.issueEntry()
		ctx := ctxFrom("10.0.9.6", "opteam")
		req := &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}
		if _, err := f.st.DB().Exec(`UPDATE team SET status = 'provisioning' WHERE id = 50`); err != nil {
			t.Fatal(err)
		}
		_, err := f.svc.ExchangeOperatorEntry(ctx, req)
		wantStatus(t, err, codes.Unavailable, "workspace is being prepared", "workspace not ready")
		if f.count(`SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, HashToken(code)) != 1 {
			t.Fatal("not-ready workspace spent the code")
		}
		if _, err := f.st.DB().Exec(`UPDATE team SET status = 'active' WHERE id = 50`); err != nil {
			t.Fatal(err)
		}
		if ex, err := f.svc.ExchangeOperatorEntry(ctx, req); err != nil || ex.GetToken() == "" {
			t.Fatalf("retry after ready = %v, %v", ex, err)
		}
	})
}

func TestOperatorEntryLimiterIsolation(t *testing.T) {
	t.Run("malformed requests spend nothing", func(t *testing.T) {
		f, _ := operatorEntryFlow(t)
		seedProfiles(t, f)
		const ip = "10.0.9.7"
		ctx := ctxFrom(ip, "opteam")
		for i := 0; i < MaxCodeTriesPerIPHr; i++ {
			_, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{})
			wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "malformed operator entry")
		}
		code := f.issueEntry()
		if ex, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}); err != nil || ex.GetToken() == "" {
			t.Fatalf("operator entry after malformed requests = %v, %v", ex, err)
		}
		provider, err := f.svc.IssueSignInCode(context.Background(), 301, 0, hsChallenge)
		if err != nil {
			t.Fatal(err)
		}
		if ex, err := f.svc.ExchangeSignInCode(ctxFrom(ip, ""), &auth.ExchangeSignInCodeRequest{Code: provider, Verifier: hsVerifier}); err != nil || ex.GetToken() == "" {
			t.Fatalf("provider exchange after malformed requests = %v, %v", ex, err)
		}
	})

	t.Run("wrong codes exhaust only operator entry", func(t *testing.T) {
		f, _ := operatorEntryFlow(t)
		seedProfiles(t, f)
		const ip = "10.0.9.8"
		ctx := ctxFrom(ip, "opteam")
		for i := 0; i < MaxCodeTriesPerIPHr; i++ {
			wrong, _, err := NewOperatorCode()
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: wrong, Verifier: hsVerifier})
			wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "unknown operator code")
		}
		code := f.issueEntry()
		_, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
		wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "operator-entry bucket exhausted")

		provider, err := f.svc.IssueSignInCode(context.Background(), 301, 0, hsChallenge)
		if err != nil {
			t.Fatal(err)
		}
		if ex, err := f.svc.ExchangeSignInCode(ctxFrom(ip, ""), &auth.ExchangeSignInCodeRequest{Code: provider, Verifier: hsVerifier}); err != nil || ex.GetToken() == "" {
			t.Fatalf("provider exchange after operator limit = %v, %v", ex, err)
		}
		if ex, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.9", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}); err != nil || ex.GetToken() == "" {
			t.Fatalf("operator entry from another IP = %v, %v", ex, err)
		}
	})
}

func TestExchangeOperatorEntryExpired(t *testing.T) {
	f, _ := operatorEntryFlow(t)
	code := f.issueEntry()
	f.clock = f.clock.Add(OperatorEntryCodeTTL)
	_, err := f.svc.ExchangeOperatorEntry(ctxFrom("10.0.9.1", "opteam"), &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "at the expiry deadline")
	if f.count(`SELECT COUNT(*) FROM user_session WHERE aud = 'team'`) != 0 {
		t.Fatal("expired code opened a team session")
	}
}

func TestOperatorEntryAfterRemoval(t *testing.T) {
	f, console := operatorEntryFlow(t)
	ctx := ctxFrom("10.0.9.3", "opteam")
	req := &auth.ExchangeOperatorEntryRequest{Code: f.issueEntry(), Verifier: hsVerifier}
	f.svc.d.Config.OperatorEmails = ""
	if err := f.svc.SyncOperators(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.ExchangeOperatorEntry(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "operator removed")
	if f.count(`SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, HashToken(req.GetCode())) != 0 {
		t.Fatal("removed operator's code survived the refusal")
	}
	f.wantSessionDead(console, "operator removed")

	f.svc.d.Config.OperatorEmails = totpOp
	if err := f.svc.SyncOperators(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ExchangeOperatorEntry(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "operator re-listed")
}
