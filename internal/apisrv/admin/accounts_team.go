package admin

import (
	"context"
	"slices"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The legacy accounts screen (team #1, feature local_accounts) writes the same people the team
// screen does. In teams mode every write of it goes through the team screen's rules before the
// first write: the team has local accounts on and is writable, the caller is an owner or an entered
// operator, and a target who is an active member passes creatorGuard (the creator; every owner while
// the team has no recorded creator). Rights and role then take the team screen's write path, which
// revokes the member's sessions; an admins row with no membership is inert and keeps the legacy rules.

// teamAccount checks a legacy account write in teams mode. username "" checks the caller alone (a
// create). m is nil when the admins row has no active membership.
func (s *Server) teamAccount(ctx context.Context, username string) (peopleCtx, *platformstore.ConsoleMember, error) {
	p, err := s.changer(ctx)
	if err != nil {
		return peopleCtx{}, nil, err
	}
	if !slices.Contains(p.w.Features, feature.LocalAccounts) {
		return peopleCtx{}, nil, status.Error(codes.PermissionDenied, "feature_off")
	}
	if p.w.ReadOnly {
		return peopleCtx{}, nil, status.Error(codes.FailedPrecondition, "team_read_only")
	}
	if username == "" {
		return p, nil, nil
	}
	m, err := s.member(ctx, p, username)
	if status.Code(err) == codes.NotFound {
		return p, nil, nil
	}
	if err != nil {
		return peopleCtx{}, nil, err
	}
	if err := creatorGuard(p, m); err != nil {
		return peopleCtx{}, nil, err
	}
	return p, &m, nil
}

// updateMemberAccount is UpdateAccountPermissions for an active member: is_super is the role (the
// team screen's role change), the permission set is a member's rights (the team screen's staged
// write: disabled, written, sessions revoked, enabled). An owner kept an owner writes nothing: the
// rights the row keeps for a later demotion are not wiped by the screen's empty set.
func (s *Server) updateMemberAccount(ctx context.Context, p peopleCtx, m platformstore.ConsoleMember, super bool, perms []entity.AdminPermission) error {
	if super {
		if m.Role == roleOwner {
			return nil
		}
		return s.setRole(ctx, p, m, roleOwner)
	}
	if m.Role == roleOwner {
		if err := s.setRole(ctx, p, m, roleMember); err != nil {
			return err
		}
	}
	ch, err := s.applyAccess(ctx, m.Handle, perms, s.memberPlane(ctx, p, m))
	if err != nil {
		return err
	}
	s.peopleAudit(ctx, p, "member_access", map[string]string{"handle": ch.Handle, "grants": grantsDetail(perms), "via": "accounts"})
	return nil
}

// accountReply re-reads an account after a write.
func (s *Server) accountReply(ctx context.Context, username string) (*pb_admin.UpdateAccountPermissionsResponse, error) {
	account, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Error(codes.Internal, "permissions updated but account could not be read back")
	}
	return &pb_admin.UpdateAccountPermissionsResponse{Account: toProtoAccount(account)}, nil
}
