package auth

import (
	"context"

	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
)

func (s *Server) ExchangeOperatorEntry(ctx context.Context, req *auth.ExchangeOperatorEntryRequest) (*auth.ExchangeOperatorEntryResponse, error) {
	svc, err := s.identity()
	if err != nil {
		return nil, err
	}
	return svc.ExchangeOperatorEntry(ctx, req)
}
