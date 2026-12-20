package platformauth

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
)

// errSettling: the person's rights are being written right now; the page asks once more shortly.
func errSettling() error { return status.Error(codes.Unavailable, "rights are being updated") }

// RefreshTeamSession (accounts-flow D1): a team token whose session a change of the person's rights
// ended is swapped, once, for a token with the current rights, so a toggle in the people screen does
// not send the person to sign in. The old token itself stays refused everywhere else. The new token
// keeps the old one's expiry (a refresh never extends a sign-in). Refused like a dead token
// (unauthenticated) unless the request names the token's team (requestedTeamID, from Host / X-Team)
// and platformstore.RefreshTeamSession finds the session marked and the account,
// membership, team and device chain live; UNAVAILABLE while the rights are mid-write (the page asks
// again; the old session is not spent by that answer).
func (s *Service) RefreshTeamSession(ctx context.Context, token string, requestedTeamID int64) (*auth.RefreshTeamSessionResponse, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	claims, err := jwt.VerifyTeamToken(s.d.JWT, token, &jwt.Expectations{Audience: jwt.AudTeam})
	if err != nil || claims.Legacy || claims.Operator || claims.Audience != jwt.AudTeam || requestedTeamID != claims.TeamID ||
		claims.SessionID == "" || claims.UserID <= 0 || claims.TeamID <= 0 || claims.Handle == "" {
		return nil, errAuth()
	}
	now := s.now()
	ttl := claims.Expires.Sub(now)
	if ttl <= 0 {
		return nil, errAuth()
	}
	team, err := s.d.Store.Directory().ByID(ctx, claims.TeamID)
	if err != nil || team.DBName == "" {
		return nil, errAuth()
	}
	if s.schemaBehind(team) {
		return nil, errUpdating()
	}
	// Before the swap: rights mid-write (the row staged disabled, or the role not mirrored yet) are
	// answered UNAVAILABLE and nothing is spent.
	if _, err := s.settledRights(ctx, team, claims.UserID, claims.Handle); err != nil {
		return nil, err
	}
	sid, err := NewSessionID()
	if err != nil {
		s.log(ctx, "session id", err)
		return nil, errInternal()
	}
	ctx = withSessionClient(ctx)
	u, ok, err := s.d.Store.RefreshTeamSession(ctx, claims.SessionID, sid, claims.UserID, claims.TeamID, now)
	switch {
	case errors.Is(err, platformstore.ErrCredentialsChanged):
		return nil, errAuth()
	case err != nil:
		s.log(ctx, "refresh team session", err)
		return nil, errInternal()
	case !ok:
		return nil, errAuth()
	}
	// After the commit: the rights read now are at least as new as any change that ran before it; a
	// change that runs after it revokes and marks the new session in turn.
	acc, err := s.settledRights(ctx, team, u.ID, u.Handle)
	if err != nil {
		if status.Code(err) != codes.Unavailable {
			if rerr := s.d.Store.RevokeSession(ctx, sid, now); rerr != nil {
				s.log(ctx, "revoke session", rerr)
			}
			return nil, err
		}
		// Mid-write after the swap: the new session ends as a rights change ends it, and its token
		// carries no rights; its first call is refused and swaps it again.
		if rerr := s.d.Store.MarkRightsRevoked(ctx, sid, now); rerr != nil {
			s.log(ctx, "mark rights revoked", rerr)
			_ = s.d.Store.RevokeSession(ctx, sid, now)
			return nil, errInternal()
		}
		acc = TeamAccount{}
	}
	tok, err := s.mint(ctx, u, sid, team.ID, jwt.AudTeam, ttl, acc.Super, rbac.EncodePermissions(acc.Perms), now)
	if err != nil {
		return nil, err
	}
	s.audit(ctx, u.ID, team.ID, "signin", map[string]string{"target": "refresh"})
	return &auth.RefreshTeamSessionResponse{Token: tok}, nil
}

// settledRights reads the person's team-side row and membership: refused (unauthenticated) when
// either is gone, UNAVAILABLE while they disagree (a toggle stages the row disabled before the
// sessions end; a role change ends them before its mirror writes is_super).
func (s *Service) settledRights(ctx context.Context, team tenant.Team, userID int64, handle string) (TeamAccount, error) {
	m, ok, err := s.d.Store.Membership(ctx, userID, team.ID)
	if err != nil {
		s.log(ctx, "membership", err)
		return TeamAccount{}, errInternal()
	}
	if !ok {
		return TeamAccount{}, errAuth()
	}
	acc, found, err := s.d.Hooks.TeamAccount(ctx, team, handle)
	if err != nil {
		s.log(ctx, "team account", err)
		return TeamAccount{}, errInternal()
	}
	if !found {
		return TeamAccount{}, errAuth()
	}
	if acc.Disabled || acc.Super != (m.Role == "owner") {
		return TeamAccount{}, errSettling()
	}
	return acc, nil
}
