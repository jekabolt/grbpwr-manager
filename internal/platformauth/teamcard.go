package platformauth

import (
	"context"
	"errors"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetTeamCard is a team's public card by its address: its name and its logo (empty: none). Public
// like the team logo route, on the caller's per-IP limit (apisrv). A team that has a host answers
// — active or suspended, alike: the card does not say which (a suspended team's address, logo and
// join page already answer as a live one's do). Everything else answers the one not_found: no such
// address, a deleted team, one still pending, awaiting review or being set up.
func (s *Service) GetTeamCard(ctx context.Context, req *auth.GetTeamCardRequest) (*auth.GetTeamCardResponse, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	slug := strings.ToLower(strings.TrimSpace(req.GetSlug()))
	// One host label, not ValidSlug: a team keeps an address made under older rules (or team #1's
	// reserved one), and the card answers whatever address answers.
	if !cardSlug(slug) {
		return nil, errNoTeamCard()
	}
	team, err := s.d.Store.Directory().BySlug(ctx, slug)
	if errors.Is(err, tenant.ErrNotFound) {
		return nil, errNoTeamCard()
	}
	if err != nil {
		s.log(ctx, "team card", err)
		return nil, errInternal()
	}
	if team.Status != tenant.StatusActive && team.Status != tenant.StatusSuspended {
		return nil, errNoTeamCard()
	}
	resp := &auth.GetTeamCardResponse{Name: team.Name}
	logo, ok, err := s.d.Store.TeamLogoMetaBySlug(ctx, team.Slug)
	if err != nil {
		s.log(ctx, "team card logo", err)
		return nil, errInternal()
	}
	if ok {
		resp.LogoUrl = s.LogoURL(team.Slug, logo.SHA256)
	}
	return resp, nil
}

func errNoTeamCard() error { return status.Error(codes.NotFound, "not_found") }

// cardSlug: one lowercase DNS label, a-z, 0-9 and inner hyphens, 1–63 long.
func cardSlug(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
