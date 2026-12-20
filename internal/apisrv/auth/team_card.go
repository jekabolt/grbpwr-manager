package auth

import (
	"context"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetTeamCard is a team's public card (name and logo) by its address: no sign-in, on the per-IP
// limit of the public team logo route (its own bucket of the same size, so a page that reads the
// card and then the logo does not halve the logo's budget).
func (s *Server) GetTeamCard(ctx context.Context, req *auth.GetTeamCardRequest) (*auth.GetTeamCardResponse, error) {
	svc, err := s.identity()
	if err != nil {
		return nil, err
	}
	if s.rateLimiter != nil && !s.rateLimiter.cardIP.Allow(middleware.GetClientIP(ctx)) {
		return nil, status.Error(codes.ResourceExhausted, "too many requests")
	}
	return svc.GetTeamCard(ctx, req)
}
