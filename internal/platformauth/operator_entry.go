package platformauth

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/metadata"
)

// ExchangeOperatorEntry spends only EnterTeam codes. The operator prefix is
// part of the stored hash. The store also requires the issuing console session.
func (s *Service) ExchangeOperatorEntry(ctx context.Context, req *auth.ExchangeOperatorEntryRequest) (*auth.ExchangeOperatorEntryResponse, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	slug := tenant.HeaderSlug(ctx)
	code := strings.TrimSpace(req.GetCode())
	if slug == "" || len(metadata.ValueFromIncomingContext(ctx, "x-team")) != 1 ||
		(tenant.ValidSlug(slug) != nil && !tenant.IsReservedSlug(slug)) ||
		!isOperatorCode(code) || len(code) != len(OperatorCodePrefix)+base64.RawURLEncoding.EncodedLen(tokenBytes) ||
		!platformstore.ValidVerifier(req.GetVerifier()) {
		return nil, errCode()
	}
	if !s.operatorEntryIP.Allow(middleware.GetClientIP(ctx)) {
		return nil, errCode()
	}
	tok, err := s.exchangeOperatorToken(ctx, platformstore.OperatorEntry{
		TeamSlug: slug, TokenHash: HashToken(code), Verifier: req.GetVerifier(), SchemaBehind: s.schemaBehind,
	})
	if err != nil {
		return nil, err
	}
	return &auth.ExchangeOperatorEntryResponse{Token: tok}, nil
}

// Both RPCs spend the same single-use code and mint the same operator claims.
func (s *Service) exchangeOperatorToken(ctx context.Context, p platformstore.OperatorEntry) (string, error) {
	sid, err := NewSessionID()
	if err != nil {
		s.log(ctx, "session id", err)
		return "", errInternal()
	}
	ctx = withSessionClient(ctx)
	now := s.now()
	p.SID, p.Now, p.Live = sid, now, s.liveness(now)
	res, err := s.d.Store.ExchangeOperatorEntry(ctx, p)
	switch {
	case errors.Is(err, platformstore.ErrTeamNotReady):
		teamID := res.Team.ID
		if teamID == 0 {
			teamID = p.TeamID
		}
		if teamID != 0 {
			s.d.Store.Directory().Invalidate(teamID)
		}
		return "", errNotReady()
	case errors.Is(err, platformstore.ErrTeamUpdating):
		return "", errUpdating()
	case errors.Is(err, platformstore.ErrTokenInvalid):
		return "", errCode()
	case err != nil:
		s.log(ctx, "exchange operator entry", err)
		return "", errInternal()
	}

	ttl := s.operatorTokenTTL(res.Console.CreatedAt, now)
	if ttl < time.Second {
		if err := s.d.Store.RevokeSession(ctx, sid, now); err != nil {
			s.log(ctx, "revoke session", err)
		}
		return "", errCode()
	}
	tok, err := jwt.NewTeamTokenAt(s.d.JWT, ttl, jwt.TeamClaims{
		Handle: OperatorActor, UserID: res.User.ID, TeamID: res.Team.ID, SessionID: sid,
		Audience: jwt.AudTeam, Super: true, Operator: true,
	}, now)
	if err != nil {
		s.log(ctx, "mint operator token", err)
		if rerr := s.d.Store.RevokeSession(ctx, sid, now); rerr != nil {
			s.log(ctx, "revoke session", rerr)
		}
		return "", errInternal()
	}
	s.audit(ctx, res.User.ID, res.Team.ID, "operator_signin", map[string]string{"slug": res.Team.Slug})
	return tok, nil
}

// JWT expiry has whole-second precision. Never issue past the console's
// original deadline, even when the code was issued in its last minutes.
func (s *Service) operatorTokenTTL(opened, now time.Time) time.Duration {
	deadline := opened.Add(s.d.TeamTTL).Truncate(time.Second)
	return min(OperatorTTL, s.d.TeamTTL, deadline.Sub(now))
}
