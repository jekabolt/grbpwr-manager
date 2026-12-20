package platform

import (
	"context"
	"errors"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetTeamCreator records who created the team (console only, audited). Other owners then cannot
// change that person's role or rights or remove them; until it is recorded, a team without one
// (team #1) guards every owner from the others. The handle must be an active owner of the team.
// Recording the same person again changes nothing and writes no audit line. Answers the team's
// members, the creator marked.
func (s *Server) SetTeamCreator(ctx context.Context, req *pb_admin.SetTeamCreatorRequest) (*pb_admin.SetTeamCreatorResponse, error) {
	c, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	handle := strings.ToLower(strings.TrimSpace(req.GetHandle()))
	if handle == "" {
		return nil, status.Error(codes.InvalidArgument, "handle_required")
	}
	t, err := s.team(ctx, req.GetTeamSlug())
	if err != nil {
		return nil, err
	}
	prev, _, err := s.st.SetTeamCreator(ctx, t.ID, handle)
	if errors.Is(err, platformstore.ErrCreatorNotOwner) {
		return nil, status.Error(codes.FailedPrecondition, "not_owner")
	}
	if err != nil {
		return nil, storeErr(ctx, "set team creator", err)
	}
	if prev != handle {
		s.audit(ctx, c.UserID, t.ID, "team_creator", map[string]string{"handle": handle, "previous": prev})
	}
	members, err := s.st.TeamMembers(ctx, t.ID)
	if err != nil {
		return nil, storeErr(ctx, "team members", err)
	}
	return &pb_admin.SetTeamCreatorResponse{Members: membersPB(members)}, nil
}
