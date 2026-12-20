package platformauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// The team → root bridge (accounts-flow C1) end to end on the control plane: a team token trades
// itself for a root sign-in code, the root session joins the device, and nothing it opens outlives
// that device.

const (
	bridgeTeam2SID = "bridgeannateam200000000000000000"
	bridgeTeam3SID = "bridgeannateam300000000000000000"
)

// seedBridge is seedProfiles with anna a member of a second team (prof-beta) whose admins row
// exists, and her team session in prof-alpha (a device of its own) opened at the flow's clock.
func seedBridge(t *testing.T, f *flow) {
	t.Helper()
	seedProfiles(t, f)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO team_member (team_id, user_id, role, status, entry_pending) VALUES (31, 301, 'member', 'active', 0)`, nil},
		{`UPDATE user_session SET created_at = ? WHERE user_id = 301`, []any{f.clock}},
	} {
		if _, err := f.st.DB().Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	f.teams.mu.Lock()
	f.teams.ensured["prof-anna"] = nil
	f.teams.mu.Unlock()
}

func (f *flow) tokenExp(tok string) time.Time {
	f.t.Helper()
	jt, err := f.svc.d.JWT.Decode(tok)
	if err != nil {
		f.t.Fatal(err)
	}
	return jt.Expiration()
}

func (f *flow) sessionParent(sid string) string {
	f.t.Helper()
	var p []string
	if err := f.st.DB().Select(&p, `SELECT COALESCE(parent_sid, '') FROM user_session WHERE sid = ?`, sid); err != nil || len(p) != 1 {
		f.t.Fatalf("session %s: %v %v", sid, p, err)
	}
	return p[0]
}

// pkce is a page's random verifier (it stays in the browser's cookie) and the challenge it sends.
func pkce(t *testing.T) (verifier, challenge string) {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, hex.EncodeToString(sum[:])
}

// bridge spends a root code and returns the root token with its session id.
func (f *flow) bridge(teamCtx context.Context, teamTok string) (string, string) {
	f.t.Helper()
	v, ch := pkce(f.t)
	rc, err := f.svc.IssueRootSignInCode(teamCtx, teamTok, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil || rc.GetCode() == "" {
		f.t.Fatalf("root code = %v, %v", rc, err)
	}
	ex, err := f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: v})
	if err != nil || ex.GetToken() == "" {
		f.t.Fatalf("exchange root code = %v, %v", ex, err)
	}
	jt, err := f.svc.d.JWT.Decode(ex.GetToken())
	if err != nil {
		f.t.Fatal(err)
	}
	sid, _ := jt.Get("sid")
	s, _ := sid.(string)
	return ex.GetToken(), s
}

// enter hands the root token off into slug (bound to this browser) and returns the team token.
func (f *flow) enter(rootTok, slug string) string {
	f.t.Helper()
	v, ch := pkce(f.t)
	ih, err := f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), rootTok, &auth.IssueHandoffRequest{TeamSlug: slug, Challenge: ch})
	if err != nil {
		f.t.Fatalf("hand-off to %s: %v", slug, err)
	}
	ex, err := f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", slug), &auth.ExchangeHandoffRequest{Code: ih.GetCode(), Verifier: v})
	if err != nil || ex.GetToken() == "" {
		f.t.Fatalf("exchange hand-off to %s = %v, %v", slug, ex, err)
	}
	return ex.GetToken()
}

func TestRootBridgeFlow(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	annaRoot := profToken(t, f, 301, "prof-anna", profAnnaRootSID, 0, false)

	// Only a team token of the X-Team team, of a person (not an operator's entry).
	for _, c := range []struct {
		ctx  context.Context
		tok  string
		code codes.Code
		what string
	}{
		{alpha, annaRoot, codes.Unauthenticated, "a root token"},
		{alpha, profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, true), codes.Unauthenticated, "an operator entry"},
		{ctxFrom("10.9.0.1", "prof-beta"), anna, codes.PermissionDenied, "another team's X-Team"},
		{ctxFrom("10.9.0.1", ""), anna, codes.PermissionDenied, "no X-Team"},
		{alpha, "garbage", codes.Unauthenticated, "garbage"},
	} {
		_, ch := pkce(t)
		_, err := f.svc.IssueRootSignInCode(c.ctx, c.tok, &auth.IssueRootSignInCodeRequest{Challenge: ch})
		wantCode(t, err, c.code, c.what)
	}
	// No challenge, or one that is not a sha256 in lowercase hex: refused before anything is stored.
	v, ch := pkce(t)
	for _, bad := range []string{"", "short", ch[:63] + "g", "A" + ch[1:], ch + "00"} {
		_, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: bad})
		wantKey(t, err, codes.InvalidArgument, "bad_challenge", "challenge "+bad)
	}

	// The code: single use, 60 seconds, a root session of at most BridgeRootTTL in the device.
	rc, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := f.st.DB().Get(&stored, `SELECT COUNT(*) FROM email_token WHERE user_id = 301 AND purpose = 'signin' AND token_hash = ? AND parent_sid = ? AND team_id IS NULL AND code_hash = ?`,
		HashToken(rc.GetCode()), profAnnaTeamSID, ch); err != nil || stored != 1 {
		t.Fatalf("stored root code rows = %d, %v (want one hashed row from the team session, bound to the challenge)", stored, err)
	}
	// Break the lock: a code an attacker minted with their own team token and planted in someone
	// else's browser by a link arrives without the verifier, which stays in the attacker's browser.
	// No verifier, another one, the challenge itself: all refused, and the code is left for its own
	// browser.
	other, _ := pkce(t)
	for _, wrong := range []string{"", other, ch, v + "x"} {
		_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: wrong})
		wantCode(t, err, codes.InvalidArgument, "a root code with verifier "+wrong)
	}
	// The address no longer matters: the same browser on another network spends it.
	ex, err := f.svc.ExchangeSignInCode(ctxFrom("10.66.0.9", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: v})
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.GetTeams()) != 2 || ex.GetEnterTeamSlug() != "" {
		t.Fatalf("teams after the bridge = %v (enter %q), want both teams", ex.GetTeams(), ex.GetEnterTeamSlug())
	}
	if exp := f.tokenExp(ex.GetToken()); exp.After(f.clock.Add(BridgeRootTTL + time.Second)) {
		t.Fatalf("bridged root expires %v, want at most %v after %v", exp, BridgeRootTTL, f.clock)
	}
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "the same code twice")
	late, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	// Its 60 seconds over (the expiry moved back: the flow's clock must not run ahead of the
	// wall clock the tokens are checked on).
	if _, err := f.st.DB().Exec(`UPDATE email_token SET expires_at = ? WHERE token_hash = ?`,
		f.clock.Add(-time.Millisecond), HashToken(late.GetCode())); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: late.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "a code past 60 seconds")

	root, rootSID := f.bridge(alpha, anna)
	if p := f.sessionParent(rootSID); p != profAnnaTeamSID {
		t.Fatalf("bridged root parent = %q, want the team session's chain", p)
	}
	// The bridged root is a limited root token: the list and a hand-off into the other team; the
	// team session it opens is in the same device chain.
	if lt, err := f.svc.ListMyTeams(ctxFrom("10.9.0.1", ""), root, &auth.ListMyTeamsRequest{}); err != nil || len(lt.GetTeams()) != 2 {
		t.Fatalf("list with the bridged root = %v, %v", lt, err)
	}
	// Every hand-off is bound to the browser that asked: none is issued without a challenge (an
	// older page) or with a bad one, and a bound code is spent only with its verifier (break the
	// lock: the code alone, as a link carries it, is refused and stays spendable).
	hv, hch := pkce(t)
	for _, bad := range []string{"", "nothex", strings.ToUpper(hch)} {
		_, err = f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), root, &auth.IssueHandoffRequest{TeamSlug: "prof-beta", Challenge: bad})
		wantKey(t, err, codes.InvalidArgument, "bad_challenge", "a hand-off with challenge "+bad)
	}
	bound, err := f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), root, &auth.IssueHandoffRequest{TeamSlug: "prof-beta", Challenge: hch})
	if err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []string{"", hv[:42], hv + "!", other, hch} {
		_, err = f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", "prof-beta"), &auth.ExchangeHandoffRequest{Code: bound.GetCode(), Verifier: wrong})
		wantCode(t, err, codes.InvalidArgument, "a bound hand-off with verifier "+wrong)
	}
	if ex, err := f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", "prof-beta"), &auth.ExchangeHandoffRequest{Code: bound.GetCode(), Verifier: hv}); err != nil || ex.GetToken() == "" {
		t.Fatalf("bound hand-off with its verifier = %v, %v", ex, err)
	}
	// Ending a session that is not the chain's head (here the second team's, as a removal from that
	// team does) leaves its siblings alone: the head and the bridged root stay live and usable until
	// the device itself signs out (below).
	if _, err := f.st.DB().Exec(`UPDATE user_session SET revoked_at = NOW(3) WHERE user_id = 301 AND team_id = 31`); err != nil {
		t.Fatal(err)
	}
	if f.revokedSIDs(profAnnaTeamSID, rootSID) != 0 {
		t.Fatal("ending a non-head session of the chain ended its head or the bridged root")
	}
	if lt, err := f.svc.ListMyTeams(ctxFrom("10.9.0.1", ""), root, &auth.ListMyTeamsRequest{}); err != nil || len(lt.GetTeams()) != 2 {
		t.Fatalf("bridged root after a non-head session ended = %v, %v", lt, err)
	}
	if _, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch}); err != nil {
		t.Fatalf("the head team session after a non-head session ended: %v", err)
	}
	beta := f.enter(root, "prof-beta")
	var betaSID string
	if err := f.st.DB().Get(&betaSID, `SELECT sid FROM user_session WHERE user_id = 301 AND team_id = 31 AND revoked_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if p := f.sessionParent(betaSID); p != profAnnaTeamSID {
		t.Fatalf("team session from the bridged root: parent %q, want the device chain", p)
	}
	// The person's own root sees that chain as one device.
	ls, err := f.svc.ListMySessions(ctxFrom("10.9.0.2", ""), annaRoot, &auth.ListMySessionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	devices := 0
	for _, d := range ls.GetSessions() {
		if d.GetKey() == deviceKey(profAnnaTeamSID) {
			devices++
		}
	}
	if devices != 1 {
		t.Fatalf("devices seen from the root = %v, want the bridged chain once", ls)
	}
	// From the second team back to the root: the same device again.
	_, root2SID := f.bridge(ctxFrom("10.9.0.1", "prof-beta"), beta)
	if p := f.sessionParent(root2SID); p != profAnnaTeamSID {
		t.Fatalf("second bridged root parent = %q", p)
	}

	// The device signed out from anna's other device: everything the bridge opened ends with it, and
	// codes still in flight are refused.
	pendingRoot, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	pendingHandoff, err := f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), root, &auth.IssueHandoffRequest{TeamSlug: "prof-alpha", Challenge: hch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RevokeMySession(ctxFrom("10.9.0.2", ""), annaRoot, &auth.RevokeMySessionRequest{Key: deviceKey(profAnnaTeamSID)}); err != nil {
		t.Fatal(err)
	}
	if n := f.revokedSIDs(profAnnaTeamSID, rootSID, root2SID, betaSID); n != 4 {
		t.Fatalf("device sign-out revoked %d of the 4 sessions of the chain", n)
	}
	if f.revokedSIDs(profAnnaRootSID) != 0 {
		t.Fatal("device sign-out ended the other device")
	}
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: pendingRoot.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "a root code of a signed-out device")
	_, err = f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", "prof-alpha"), &auth.ExchangeHandoffRequest{Code: pendingHandoff.GetCode(), Verifier: hv})
	wantCode(t, err, codes.InvalidArgument, "a hand-off of a signed-out bridged root")
	_, err = f.svc.ListMyTeams(ctxFrom("10.9.0.1", ""), root, &auth.ListMyTeamsRequest{})
	wantCode(t, err, codes.Unauthenticated, "the bridged root after the device sign-out")
	_, err = f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	wantCode(t, err, codes.Unauthenticated, "the bridged team session after the device sign-out")
}

func TestRootBridgeRefusals(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	v, ch := pkce(t)

	// A code issued, then the person is taken off the team (membership and its sessions, as
	// RemoveMember does): the code is refused, and no new one is issued.
	rc, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE team_member SET status = 'removed' WHERE team_id = 30 AND user_id = 301`,
		`UPDATE user_session SET revoked_at = NOW(3) WHERE team_id = 30 AND user_id = 301`,
	} {
		if _, err := f.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "a root code of a removed member")
	_, err = f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	wantCode(t, err, codes.Unauthenticated, "a removed member's team token")

	// A deleted team issues none.
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, created_at) VALUES (?, 301, 31, 'team', ?)`, bridgeTeam2SID, f.clock); err != nil {
		t.Fatal(err)
	}
	betaTok := profToken(t, f, 301, "prof-anna", bridgeTeam2SID, 31, false)
	if _, err := f.st.DB().Exec(`UPDATE team SET status = 'deleted' WHERE id = 31`); err != nil {
		t.Fatal(err)
	}
	f.st.Directory().Invalidate(31)
	_, err = f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), betaTok, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err == nil {
		t.Fatal("a deleted team issued a root code")
	}
	if _, err := f.st.DB().Exec(`UPDATE team SET status = 'active' WHERE id = 31`); err != nil {
		t.Fatal(err)
	}
	f.st.Directory().Invalidate(31)

	// An account that stopped being active.
	rc, err = f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), betaTok, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DB().Exec(`UPDATE platform_user SET status = 'disabled' WHERE id = 301`); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: rc.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "a root code of a disabled account")
}

// Bouncing between the hosts never stretches a session: every token the bridge leads to dies when
// the device's first session would.
func TestRootBridgeKeepsTheDeviceDeadline(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	// A team session opened 59 minutes ago (TeamTTL is an hour in the flow): one minute left.
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, created_at) VALUES (?, 301, 30, 'team', ?)`,
		bridgeTeam3SID, f.clock.Add(-59*time.Minute)); err != nil {
		t.Fatal(err)
	}
	old := profToken(t, f, 301, "prof-anna", bridgeTeam3SID, 30, false)
	deadline := f.clock.Add(time.Minute)
	root, _ := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), old)
	if exp := f.tokenExp(root); exp.After(deadline.Add(time.Second)) {
		t.Fatalf("bridged root expires %v, after the device's deadline %v", exp, deadline)
	}
	beta := f.enter(root, "prof-beta")
	if exp := f.tokenExp(beta); exp.After(deadline.Add(time.Second)) {
		t.Fatalf("team token from the bridged root expires %v, after the device's deadline %v", exp, deadline)
	}
	root2, _ := f.bridge(ctxFrom("10.9.0.1", "prof-beta"), beta)
	if exp := f.tokenExp(root2); exp.After(deadline.Add(time.Second)) {
		t.Fatalf("second bridged root expires %v, after the device's deadline %v", exp, deadline)
	}
	// A root handed off at the last moment: the team session is refused past the deadline.
	ih, err := f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), root2, &auth.IssueHandoffRequest{TeamSlug: "prof-alpha", Challenge: hsChallenge})
	if err != nil {
		t.Fatal(err)
	}
	v, ch := pkce(t)
	early, err := f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	if err != nil {
		t.Fatal(err)
	}
	f.clock = deadline.Add(time.Second)
	_, err = f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", "prof-alpha"), &auth.ExchangeHandoffRequest{Code: ih.GetCode(), Verifier: hsVerifier})
	wantCode(t, err, codes.InvalidArgument, "a hand-off past the device's deadline")
	// Past the deadline the bridge gives nothing, even to a team token still in hand: a code issued
	// just before is refused, and no new one is issued (the root's own sign-in is the way).
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: early.GetCode(), Verifier: v})
	wantCode(t, err, codes.InvalidArgument, "a root code past the device's deadline")
	_, err = f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "a root code past the device's deadline")
}

// Times that are not whole seconds (beta, 20.12): the head stored with milliseconds, a hand-off a
// fraction into a second. A team token handed off from a bridged root still bridges: its exp is the
// head's deadline second, not up to two seconds short of it (which the bridge refused as a token
// shorter than its head, full_sign_in, and the header's list lost the other teams).
func TestRootBridgeFractionalSeconds(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	base := f.clock
	opened := base.Add(-59*time.Minute + 200*time.Millisecond)
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, created_at) VALUES (?, 301, 30, 'team', ?)`,
		bridgeTeam3SID, opened); err != nil {
		t.Fatal(err)
	}
	old := profToken(t, f, 301, "prof-anna", bridgeTeam3SID, 30, false)
	deadline := opened.Add(f.svc.d.TeamTTL)
	// .9 into a second, never ahead of the wall clock the tokens are checked on
	f.clock = base.Add(-100 * time.Millisecond)
	root, _ := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), old)
	beta := f.enter(root, "prof-beta")
	for name, tok := range map[string]string{"bridged root": root, "team token": beta} {
		exp := f.tokenExp(tok)
		if exp.After(deadline) || deadline.Sub(exp) >= time.Second {
			t.Fatalf("%s expires %v, want the second of the device's deadline %v", name, exp, deadline)
		}
	}
	// the list from team b: the bridge again, from the handed-off token
	root2, _ := f.bridge(ctxFrom("10.9.0.1", "prof-beta"), beta)
	if exp := f.tokenExp(root2); exp.After(deadline) {
		t.Fatalf("second bridged root expires %v, after the device's deadline %v", exp, deadline)
	}
}

func TestRootBridgeLimit(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	_, ch := pkce(t)
	for i := 0; i < MaxRootCodesPerHr; i++ {
		if _, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch}); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
	}
	_, err := f.svc.IssueRootSignInCode(alpha, anna, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	wantCode(t, err, codes.ResourceExhausted, "one code over the hourly cap")
}

// A root the bridge opened is limited: it lists the person's teams, hands off into them, creates a
// team and accepts its own invite (C10: the team header's `new workspace` and `join`), and signs
// out; every other call that takes a root token is full_sign_in, which the page answers with the
// site's own sign-in. Break the lock: a stolen team token, bridged, cannot use a join link, read or
// change the account, see or end its devices, or link Google.
func TestRootBridgeRootIsLimited(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	annaRoot := profToken(t, f, 301, "prof-anna", profAnnaRootSID, 0, false)
	root, rootSID := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), anna)
	ctx := ctxFrom("10.9.0.1", "")

	calls := map[string]func(tok string) error{
		"JoinTeam": func(tok string) error {
			_, err := f.svc.JoinTeam(ctx, tok, 31, &auth.JoinTeamRequest{})
			return err
		},
		"GetMyProfile": func(tok string) error {
			_, err := f.svc.GetMyProfile(ctx, tok, &auth.GetMyProfileRequest{})
			return err
		},
		"UpdateMyProfile": func(tok string) error {
			_, err := f.svc.UpdateMyProfile(ctx, tok, &auth.UpdateMyProfileRequest{})
			return err
		},
		"SetMyAvatar": func(tok string) error { _, err := f.svc.SetMyAvatar(ctx, tok, &auth.SetMyAvatarRequest{}); return err },
		"ChangeMyPassword": func(tok string) error {
			_, err := f.svc.ChangeMyPassword(ctx, tok, &auth.ChangeMyPasswordRequest{})
			return err
		},
		"ListMySessions": func(tok string) error {
			_, err := f.svc.ListMySessions(ctx, tok, &auth.ListMySessionsRequest{})
			return err
		},
		"RevokeMySession": func(tok string) error {
			_, err := f.svc.RevokeMySession(ctx, tok, &auth.RevokeMySessionRequest{Key: deviceKey(profAnnaRootSID)})
			return err
		},
		"RevokeMyOtherSessions": func(tok string) error {
			_, err := f.svc.RevokeMyOtherSessions(ctx, tok, &auth.RevokeMyOtherSessionsRequest{})
			return err
		},
		"DeleteMyAccount": func(tok string) error {
			_, err := f.svc.DeleteMyAccount(ctx, tok, &auth.DeleteMyAccountRequest{})
			return err
		},
		"FinishTeamEntry": func(tok string) error {
			_, err := f.svc.FinishTeamEntry(ctx, tok, &auth.FinishTeamEntryRequest{})
			return err
		},
		"StartGoogleLink": func(tok string) error {
			_, err := f.svc.StartGoogleLink(ctx, tok, &auth.StartGoogleLinkRequest{})
			return err
		},
		"UnlinkMyGoogle": func(tok string) error {
			_, err := f.svc.UnlinkMyGoogle(ctx, tok, &auth.UnlinkMyGoogleRequest{})
			return err
		},
	}
	for name, call := range calls {
		wantKey(t, call(root), codes.FailedPrecondition, "full_sign_in", name+" with the bridged root")
	}
	if f.revokedSIDs(profAnnaRootSID) != 0 {
		t.Fatal("the bridged root ended another device")
	}
	// The site's own root is not limited.
	if _, err := f.svc.GetMyProfile(ctx, annaRoot, &auth.GetMyProfileRequest{}); err != nil {
		t.Fatalf("profile with the root's own sign-in: %v", err)
	}
	if _, err := f.svc.ListMySessions(ctx, annaRoot, &auth.ListMySessionsRequest{}); err != nil {
		t.Fatalf("devices with the root's own sign-in: %v", err)
	}
	// What it may do: the list, a hand-off, a team of its own (the creator owns it), sign-out.
	if lt, err := f.svc.ListMyTeams(ctx, root, &auth.ListMyTeamsRequest{}); err != nil || len(lt.GetTeams()) != 2 {
		t.Fatalf("list with the bridged root = %v, %v", lt, err)
	}
	f.enter(root, "prof-beta")
	ct, err := f.svc.CreateTeam(ctx, root, &auth.CreateTeamRequest{TeamName: "bridged", TeamSlug: "prof-bridged", TermsAccepted: true})
	if err != nil || ct.GetTeam().GetSlug() != "prof-bridged" || ct.GetTeam().GetRole() != "owner" {
		t.Fatalf("create with the bridged root = %v, %v", ct, err)
	}
	var owners int
	if err := f.st.DB().Get(&owners, `SELECT COUNT(*) FROM team_member m JOIN team t ON t.id = m.team_id
WHERE t.slug = 'prof-bridged' AND m.user_id = 301 AND m.role = 'owner' AND m.status = 'active'`); err != nil || owners != 1 {
		t.Fatalf("owner of the bridged team = %d, %v", owners, err)
	}
	// Its chain's head signed out: no team, at the service and under the locks (bridgedHeadTx).
	root2, root2SID := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), anna)
	now := f.clock
	if _, err := f.st.DB().Exec(`UPDATE user_session SET revoked_at = ? WHERE sid = ?`, now, profAnnaTeamSID); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.CreateTeam(ctx, root2, &auth.CreateTeamRequest{TeamName: "head out", TeamSlug: "prof-headout", TermsAccepted: true})
	wantCode(t, err, codes.Unauthenticated, "create with a bridged root whose head signed out")
	_, err = f.st.CreateTeam(context.Background(), platformstore.CreateTeamParams{
		UserID: 301, RootSID: root2SID, RootNotBefore: now.Add(-RootSessionTTL),
		Name: "head out", Slug: "prof-headout", Now: now, TermsVersion: f.svc.d.TermsVersion, TermsAccepted: true,
	})
	if !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("create under the locks with a bridged root whose head signed out = %v", err)
	}
	if _, err := f.st.DB().Exec(`UPDATE user_session SET revoked_at = NULL WHERE sid = ?`, profAnnaTeamSID); err != nil {
		t.Fatal(err) // the head back: the sign-out below
	}
	if _, err := f.svc.SignOut(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if f.revokedSIDs(rootSID) != 1 {
		t.Fatal("sign-out did not end the bridged root")
	}
	_, err = f.svc.ListMyTeams(ctx, root, &auth.ListMyTeamsRequest{})
	wantCode(t, err, codes.Unauthenticated, "the bridged root after its sign-out")
}

// Revoking the head of a device chain ends what the bridge opened from it, though their own rows
// stay unrevoked: removed from the first team, the person's root and second-team sessions that came
// through the bridge end with it, and codes in flight are refused. A session of the second team
// opened by its own sign-in is not touched. Break the lock: before the head was read live, all of
// these went on working.
func TestRootBridgeEndsWithItsHead(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	anna := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	root, rootSID := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), anna)
	beta := f.enter(root, "prof-beta")
	var betaSID string
	if err := f.st.DB().Get(&betaSID, `SELECT sid FROM user_session WHERE user_id = 301 AND team_id = 31 AND revoked_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, created_at) VALUES (?, 301, 31, 'team', ?)`, bridgeTeam2SID, f.clock); err != nil {
		t.Fatal(err)
	}
	ownBeta := profToken(t, f, 301, "prof-anna", bridgeTeam2SID, 31, false)
	hv, hch := pkce(t)
	pending, err := f.svc.IssueHandoff(ctxFrom("10.9.0.1", ""), root, &auth.IssueHandoffRequest{TeamSlug: "prof-beta", Challenge: hch})
	if err != nil {
		t.Fatal(err)
	}
	rv, rch := pkce(t)
	pendingRoot, err := f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.IssueRootSignInCodeRequest{Challenge: rch})
	if err != nil {
		t.Fatal(err)
	}

	// Taken off the first team (RemoveMember: the membership and that team's sessions).
	for _, q := range []string{
		`UPDATE team_member SET status = 'removed' WHERE team_id = 30 AND user_id = 301`,
		`UPDATE user_session SET revoked_at = NOW(3) WHERE team_id = 30 AND user_id = 301`,
	} {
		if _, err := f.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.revokedSIDs(rootSID, betaSID); n != 0 {
		t.Fatalf("%d bridged rows revoked; the test wants them ended by the head alone", n)
	}
	_, err = f.svc.ListMyTeams(ctxFrom("10.9.0.1", ""), root, &auth.ListMyTeamsRequest{})
	wantCode(t, err, codes.Unauthenticated, "the bridged root after its head was revoked")
	_, err = f.svc.GetMyProfile(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.GetMyProfileRequest{})
	wantCode(t, err, codes.Unauthenticated, "the bridged team session after its head was revoked")
	_, err = f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-beta"), beta, &auth.IssueRootSignInCodeRequest{Challenge: rch})
	wantCode(t, err, codes.Unauthenticated, "a root code from the bridged team session after its head was revoked")
	_, err = f.svc.ExchangeHandoff(ctxFrom("10.9.0.1", "prof-beta"), &auth.ExchangeHandoffRequest{Code: pending.GetCode(), Verifier: hv})
	wantCode(t, err, codes.InvalidArgument, "a hand-off in flight after its head was revoked")
	_, err = f.svc.ExchangeSignInCode(ctxFrom("10.9.0.1", ""), &auth.ExchangeSignInCodeRequest{Code: pendingRoot.GetCode(), Verifier: rv})
	wantCode(t, err, codes.InvalidArgument, "a root code in flight after its head was revoked")
	if _, err := f.svc.GetMyProfile(ctxFrom("10.9.0.1", "prof-beta"), ownBeta, &auth.GetMyProfileRequest{}); err != nil {
		t.Fatalf("the second team's own session after the first team's removal: %v", err)
	}
}

// The bridge never hands out more time than the token that asks has: a team session whose chain
// head lives longer than the token (a team token of an hour handed off from a 30-day root) is
// full_sign_in. Break the lock: without the check that token, bridged and handed off again, came
// back as a fresh team token every time, up to the root's 30 days. With the lifetimes of prod and
// beta (team 730 h ≥ root 720 h) a team token always outlives its head, and the bridge works.
func TestRootBridgeNeverOutlivesTheToken(t *testing.T) {
	f := newFlow(t)
	seedBridge(t, f)
	if _, err := f.st.DB().Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, parent_sid, created_at) VALUES (?, 301, 30, 'team', ?, ?)`,
		bridgeTeam3SID, profAnnaRootSID, f.clock); err != nil {
		t.Fatal(err)
	}
	_, ch := pkce(t)
	short := profToken(t, f, 301, "prof-anna", bridgeTeam3SID, 30, false) // TeamTTL an hour, the root 30 days
	_, err := f.svc.IssueRootSignInCode(ctxFrom("10.9.0.1", "prof-alpha"), short, &auth.IssueRootSignInCodeRequest{Challenge: ch})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "a team token shorter than its root head")

	f.svc.d.TeamTTL = 730 * time.Hour
	long, err := jwt.NewTeamTokenAt(f.svc.d.JWT, f.svc.d.TeamTTL, jwt.TeamClaims{
		Handle: "prof-anna", UserID: 301, TeamID: 30, SessionID: bridgeTeam3SID, Audience: jwt.AudTeam,
	}, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := f.bridge(ctxFrom("10.9.0.1", "prof-alpha"), long)
	if exp := f.tokenExp(root); exp.After(f.clock.Add(BridgeRootTTL + time.Second)) {
		t.Fatalf("bridged root expires %v", exp)
	}
	beta := f.enter(root, "prof-beta")
	if head := f.clock.Add(RootSessionTTL); f.tokenExp(beta).After(head.Add(time.Second)) || f.tokenExp(beta).After(f.tokenExp(long).Add(time.Second)) {
		t.Fatalf("team token from the bridge expires %v, past the root head or the token it came from", f.tokenExp(beta))
	}
}
