package auth

import (
	"context"

	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EnterWorkspace is an account call like ListMyTeams. Only the body selects a workspace.
func (s *Server) EnterWorkspace(ctx context.Context, req *auth.EnterWorkspaceRequest) (*auth.EnterWorkspaceResponse, error) {
	svc, err := s.platformService()
	if err != nil {
		return nil, status.Error(codes.Internal, platformauth.KeyTryAgain)
	}
	if svc == nil {
		// Preserve the contract lane's wire answer with teams mode off.
		return nil, status.Error(codes.Unimplemented, "workspace entry is not implemented")
	}
	return svc.EnterWorkspace(ctx, bearer(ctx), req)
}
