package platformauth

import (
	"context"
	"errors"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The team → root bridge (accounts-flow C1). A team host has its own token only (localStorage is
// per origin); its `teams` link needs the root host's list of the person's teams, which takes a root
// token. IssueRootSignInCode trades the live team session for a 60-second, single-use sign-in code
// that the team host sends in the fragment of https://<base>/auth/oauth#code=…, where
// ExchangeSignInCode opens a root session. What it opens stays in the browser and on the device
// (platformstore bridge.go):
//
//   - the code is bound to the browser like PKCE: the page sends sha256 of a random verifier it
//     keeps in a 60-second cookie of the parent domain, the root page sends the verifier back, and a
//     code planted in another browser by a link (an attacker's own code) is never spent there;
//   - the root joins the team session's chain, a device sign-out ends it, and revoking the chain's
//     head ends every session the bridge opened from it;
//   - neither the root (at most BridgeRootTTL) nor a team session it hands off outlives the head of
//     that chain, and the bridge takes only a token that lives at least as long as that head, so a
//     stolen team token is never stretched by bouncing between the hosts;
//   - the root it opens is limited (rootCaller): the team list, a hand-off into a team and sign-out;
//     every other root call is full_sign_in, which the page answers with the site's own sign-in.

// errFullSignIn refuses what a bridged root may not do, or a bridge the session cannot lend: not a
// sign-out (FailedPrecondition, never 401), the page asks for the root's own sign-in and goes on.
func errFullSignIn() error { return status.Error(codes.FailedPrecondition, "full_sign_in") }

// errBridgeOutlives: the chain's head would outlive the token that asks (see IssueRootSignInCode).
var errBridgeOutlives = errors.New("platformauth: the device's first session outlives this token")

// IssueRootSignInCode answers a root sign-in code to a team token of the X-Team team (me: a live
// team session, an active account and membership), bound to req.challenge (64 lowercase hex, the
// sha256 of the browser's verifier; anything else is bad_challenge). Root, console, operator-entry
// and legacy tokens are sign_in_again; per account on MaxRootCodesPerHr. full_sign_in when the
// session's chain head is no longer live, or would live longer than this token: the bridge cuts
// every token it leads to at that head's deadline, so it must never be later than the token's own.
func (s *Service) IssueRootSignInCode(ctx context.Context, token string, req *auth.IssueRootSignInCodeRequest) (*auth.IssueRootSignInCodeResponse, error) {
	c, err := s.me(ctx, token)
	if err != nil {
		return nil, err
	}
	if c.TeamID <= 0 {
		return nil, errSignInAgain()
	}
	challenge := req.GetChallenge()
	if !isChallenge(challenge) {
		return nil, errBad("bad_challenge")
	}
	jt, err := s.d.JWT.Decode(token)
	if err != nil {
		return nil, errAuth()
	}
	exp := jt.Expiration()
	if !s.rootCode.Allow(c.key()) {
		return nil, errBusy()
	}
	now := s.now()
	raw, hash, err := NewToken()
	if err != nil {
		s.log(ctx, "root code", err)
		return nil, errInternal()
	}
	err = s.d.Store.IssueRootCode(ctx, platformstore.RootCode{
		UserID: c.UserID, TeamID: c.TeamID, TeamSID: c.SID, Challenge: challenge, Live: s.liveness(now),
		// JWT times are whole seconds: a second of slack for the head that is the token's own session.
		Check: func(h platformstore.BridgeHead) error {
			if s.chainDeadline(h).After(exp.Add(time.Second)) {
				return errBridgeOutlives
			}
			return nil
		},
	}, platformstore.NewToken{Purpose: PurposeSignIn, TokenHash: hash, ExpiresAt: now.Add(SignInCodeTTL)}, now)
	switch {
	case errors.Is(err, platformstore.ErrTokenInvalid):
		return nil, errAuth()
	case errors.Is(err, platformstore.ErrWrongTeamStatus):
		return nil, errNoAccess()
	case errors.Is(err, platformstore.ErrBridgeHead), errors.Is(err, errBridgeOutlives):
		return nil, errFullSignIn()
	case err != nil:
		s.log(ctx, "issue root code", err)
		return nil, errInternal()
	}
	s.audit(ctx, c.UserID, c.TeamID, "root_code", nil)
	return &auth.IssueRootSignInCodeResponse{Code: raw}, nil
}

// isChallenge: 64 lowercase hex, a sha256 written the way the store compares it.
func isChallenge(v string) bool { return platformstore.ValidChallenge(v) }

// chainDeadline is when the head of a device chain stops being live (SessionLiveness): a root
// session RootSessionTTL after it was opened, a team session TeamTTL after.
func (s *Service) chainDeadline(h platformstore.BridgeHead) time.Time {
	if h.Aud == platformstore.SessionRoot {
		return h.CreatedAt.Add(RootSessionTTL)
	}
	return h.CreatedAt.Add(s.d.TeamTTL)
}

// bridgedTTL is the lifetime of a token minted for a bridged session: ttl, cut to the deadline of
// its chain's head (nil head: ttl as is). The cut ends on the deadline's own whole second, so the
// token's exp (whole seconds, rounded down) is that second exactly: never after the head, and less
// than a second before it, which IssueRootSignInCode's check allows. Cutting the time left instead
// (rounded down, then rounded down again in exp) lost up to two seconds, and about every other
// team token handed off from a bridged root was refused the bridge (full_sign_in) on beta. Under a
// second left (or a clock step past the deadline) the head counts as ended: false, and the caller
// refuses as for an expired head.
func (s *Service) bridgedTTL(h *platformstore.BridgeHead, ttl time.Duration, now time.Time) (time.Duration, bool) {
	if h == nil {
		return ttl, true
	}
	if left := s.chainDeadline(*h).Truncate(time.Second).Sub(now); left < ttl {
		ttl = left
	}
	return ttl, ttl >= time.Second
}

// refuseEndedHead closes the session an exchange just opened under a head with no time left.
func (s *Service) refuseEndedHead(ctx context.Context, sid string, now time.Time) error {
	if err := s.d.Store.RevokeSession(ctx, sid, now); err != nil {
		s.log(ctx, "revoke session", err)
	}
	return errCode()
}
