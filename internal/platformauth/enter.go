package platformauth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EnterWorkspace exchanges a full account bearer directly for a child session.
// The signed claims identify the parent. The store checks its row, generation
// and chain in the same transaction that opens the child.
func (s *Service) EnterWorkspace(ctx context.Context, token string, req *auth.EnterWorkspaceRequest) (*auth.EnterWorkspaceResponse, error) {
	if s.usable() != nil {
		return nil, status.Error(codes.Internal, KeyTryAgain)
	}
	root, err := jwt.VerifyTeamToken(s.d.JWT, token, &jwt.Expectations{Audience: jwt.AudRoot})
	now := s.now()
	if err != nil || root.Legacy || root.Operator || root.Audience != jwt.AudRoot || !root.Expires.After(now) {
		return nil, errSignInAgain()
	}
	slug := strings.ToLower(strings.TrimSpace(req.GetTeamSlug()))
	// An existing team may hold a reserved name (grbpwr).
	if len(slug) < 3 || len(slug) > maxSlugLen || !cardSlug(slug) || strings.Contains(slug, "--") {
		return nil, errBad("bad_team")
	}
	if !s.workspaceAttempts.Allow(root.SessionID) {
		return nil, errTooManyAttempts()
	}
	sid, err := NewSessionID()
	if err != nil {
		return nil, status.Error(codes.Internal, KeyTryAgain)
	}
	ctx = withSessionClient(ctx)
	var enabledTeam int64
	member, child, err := s.d.Store.EnterWorkspace(ctx, platformstore.WorkspaceEntry{
		UserID: root.UserID, Handle: root.Handle, RootSID: root.SessionID, SID: sid, Slug: slug, Live: s.liveness(now), Now: now,
		AccountKey:    AuthAttemptKey("enter:account", caller{UserID: root.UserID}.key(), ""),
		IPKey:         AuthAttemptKey("enter:ip", "", middleware.GetClientIP(ctx)),
		IPPolicy:      platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: MaxWorkspaceEntriesPerIPHr, BlockFor: time.Hour},
		AccountPolicy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: MaxWorkspaceEntriesPerHr, BlockFor: time.Hour},
		Mint: func(g platformstore.WorkspaceGrant) (string, error) {
			token, enabled, err := s.mintEntry(ctx, g, now, root.Expires)
			if enabled {
				enabledTeam = g.Team.ID
			}
			return token, err
		},
	})
	// The join compare-and-set is idempotent and commits in the workspace
	// database independently. Audit it once, outside any control-plane retry.
	if enabledTeam != 0 {
		s.audit(ctx, root.UserID, enabledTeam, "member_enabled", map[string]string{"by": "signin"})
	}
	switch {
	case errors.Is(err, platformstore.ErrTokenInvalid), errors.Is(err, platformstore.ErrCredentialsChanged):
		return nil, errSignInAgain()
	case errors.Is(err, platformstore.ErrLimitedRoot):
		return nil, errFullSignIn()
	case errors.Is(err, platformstore.ErrNotMember):
		s.audit(ctx, root.UserID, 0, "workspace_denied", map[string]string{"reason": KeyNoAccess})
		return nil, status.Error(codes.PermissionDenied, KeyNoAccess)
	case errors.Is(err, platformstore.ErrTeamAwaitingApproval):
		return nil, errAwaiting()
	case errors.Is(err, platformstore.ErrTeamNotReady):
		return nil, status.Error(codes.Unavailable, "preparing")
	case status.Code(err) == codes.Unavailable:
		return nil, status.Error(codes.Unavailable, "updating")
	case errors.Is(err, platformstore.ErrEntryLimit):
		return nil, errTooManyAttempts()
	case err != nil:
		return nil, status.Error(codes.Internal, KeyTryAgain)
	}
	s.touch(ctx, root.SessionID)
	s.audit(ctx, root.UserID, member.TeamID, "signin", map[string]string{"target": "workspace"})
	return &auth.EnterWorkspaceResponse{Token: child, Team: s.teamRefs([]platformstore.MemberTeam{member})[0]}, nil
}

// mintEntry bounds exp by both the root row's age and the signed bearer's
// expiry. The account may have expired while waiting for locks or workspace
// permissions. The bool records whether sign-in finished a staged join.
func (s *Service) mintEntry(ctx context.Context, g platformstore.WorkspaceGrant, now, rootExpiry time.Time) (string, bool, error) {
	ttl, ok := entryTTL(g.Head, min(s.d.TeamTTL, rootExpiry.Sub(now)), now)
	exp := now.Add(ttl).Truncate(time.Second)
	if !ok || !exp.After(s.now()) {
		return "", false, platformstore.ErrTokenInvalid
	}
	// Bound the cross-database read while the control-plane locks are held.
	rightsCtx, cancel := context.WithTimeout(ctx, workspaceRightsTimeout)
	defer cancel()
	acc, enabled, err := s.entryRights(rightsCtx, g.Team, g.User.Handle, g.Role)
	if err != nil {
		return "", enabled, err
	}
	if rightsCtx.Err() != nil {
		return "", enabled, errInternal()
	}
	if !exp.After(s.now()) {
		return "", enabled, platformstore.ErrTokenInvalid
	}
	token, err := s.mint(ctx, g.User, g.SID, g.Team.ID, jwt.AudTeam, ttl, acc.Super, rbac.EncodePermissions(acc.Perms), now)
	return token, enabled, err
}

// entryRights runs with the active membership locked. As in settledRights,
// a role mirror still catching up cannot grant stale super rights. The last
// revoke after a mirror write will mark any session opened during that write.
func (s *Service) entryRights(ctx context.Context, team tenant.Team, handle, role string) (TeamAccount, bool, error) {
	if s.schemaBehind(team) {
		return TeamAccount{}, false, errUpdating()
	}
	if s.d.Hooks.TeamAccount == nil {
		return TeamAccount{}, false, errInternal()
	}
	acc, found, enabled, err := s.signInAccount(ctx, team, handle, func(staged TeamAccount) (bool, error) {
		return role != "" && staged.Super == (role == "owner"), nil
	})
	if enabled {
		// Read back what the workspace actually enabled, including its sections.
		acc, found, err = s.d.Hooks.TeamAccount(ctx, team, handle)
	}
	switch {
	case err != nil:
		return TeamAccount{}, enabled, errInternal()
	case !found || acc.Disabled:
		return TeamAccount{}, enabled, platformstore.ErrNotMember
	case acc.Super != (role == "owner"):
		return TeamAccount{}, enabled, errUpdating()
	}
	return acc, enabled, nil
}

func errFullSignIn() error { return status.Error(codes.FailedPrecondition, "full_sign_in") }

// A workspace child must expire no later than its parent, down to the JWT second.
func entryTTL(head platformstore.SessionHead, ttl time.Duration, now time.Time) (time.Duration, bool) {
	ttl = min(ttl, head.CreatedAt.Add(RootSessionTTL).Truncate(time.Second).Sub(now))
	return ttl, ttl >= time.Second
}
