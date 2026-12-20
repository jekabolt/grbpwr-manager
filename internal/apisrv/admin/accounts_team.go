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
// the team has no live creator). Rights and role then take the team screen's write path, which
// revokes the member's sessions; every other admins row write (enable or disable, the rights of a
// row with no active membership, a password reset, the delete) runs under guardAccount — the same
// team lock and guards re-checked in the write's transaction. A person whose membership is no longer
// active (removed, left) is never let back in through this screen: only a new invite does that.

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

// guardAccount runs write — a legacy handler's admins row write — in teams mode inside the store's
// account guard (platformstore.GuardAccountWrite: the team lock SetTeamCreator and every people
// change take, the actor, the membership, the creator guard, all re-checked under it; letsIn refuses a
// membership that is no longer active). refusal is the guard's answer as a status (nothing written);
// werr is write's own error, for the caller to log and map as before. Outside teams mode write runs
// alone.
func (s *Server) guardAccount(ctx context.Context, p peopleCtx, username string, letsIn bool, write func() error) (refusal, werr error) {
	if !s.teamsOn() {
		return nil, write()
	}
	err := s.platform.store.GuardAccountWrite(ctx, platformstore.AccountGuard{
		TeamID: p.w.Team.ID, Handle: username, Actor: p.actor(), LetsIn: letsIn,
	}, func() error {
		werr = write()
		return werr
	})
	if werr != nil {
		return nil, werr
	}
	if err != nil {
		return peopleErr(ctx, "account write", err), nil
	}
	return nil, nil
}

// accountReply re-reads an account after a write.
func (s *Server) accountReply(ctx context.Context, username string) (*pb_admin.UpdateAccountPermissionsResponse, error) {
	account, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Error(codes.Internal, "permissions updated but account could not be read back")
	}
	return &pb_admin.UpdateAccountPermissionsResponse{Account: toProtoAccount(account)}, nil
}
