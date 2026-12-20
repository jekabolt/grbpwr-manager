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
	s := &Service{codeIP: ratelimit.NewLimiter(time.Hour, 1)}
	t.Cleanup(s.codeIP.Stop)
	code, hash, err := NewOperatorCode()
	if err != nil || hash != HashToken(code) || hash == HashToken(strings.TrimPrefix(code, OperatorCodePrefix)) {
		t.Fatalf("operator code must include its prefix in the hash: %v", err)
	}
	ctx := ctxFrom("10.0.9.4", "opteam")
	_, err = s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "missing code")
	if s.codeIP.GetRemaining("10.0.9.4") != 0 || s.codeIP.GetRemaining("10.0.9.5") != 1 {
		t.Fatal("attempt was not charged to the calling IP")
	}
	// A well-formed request over budget must stop before touching the store.
	_, err = s.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier})
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "over budget")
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
	code := f.issueEntry()
	ctx := ctxFrom("10.0.9.1", "opteam")
	req := &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: hsVerifier}
	refuse := func(ctx context.Context, code, verifier, what string) {
		t.Helper()
		ex, err := f.svc.ExchangeOperatorEntry(ctx, &auth.ExchangeOperatorEntryRequest{Code: code, Verifier: verifier})
		wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", what)
		if ex != nil {
			t.Fatalf("%s returned a response", what)
		}
	}
	for _, slug := range []string{"", "unknown", "prof-alpha"} {
		refuse(ctxFrom("10.0.9.1", slug), code, hsVerifier, "wrong X-Team "+slug)
	}
	f.behind[50] = true
	refuse(ctx, code, strings.Repeat("x", 43), "another browser")
	_, err := f.svc.ExchangeOperatorEntry(ctx, req)
	wantCode(t, err, codes.Unavailable, "updating workspace")
	delete(f.behind, 50)
	if f.count(`SELECT COUNT(*) FROM user_session WHERE user_id = 701 AND aud = 'team'`) != 0 {
		t.Fatal("a refused exchange created a team session")
	}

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

func TestExchangeOperatorEntryExpired(t *testing.T) {
	f, _ := operatorEntryFlow(t)
	code := f.issueEntry()
	f.clock = f.clock.Add(HandoffLongTTL)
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
	f.wantSessionDead(console, "operator removed")

	f.svc.d.Config.OperatorEmails = totpOp
	if err := f.svc.SyncOperators(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ExchangeOperatorEntry(ctx, req)
	wantStatus(t, err, codes.InvalidArgument, "invalid or expired code", "operator re-listed")
}
