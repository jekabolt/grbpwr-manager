package platformauth

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// Provider sign-in on a team's address and on a team's join link (accounts-flow S4). Both end on
// the root result page like every provider sign-in; the team rides on the sign-in code, and the
// exchange answers it as enter_team_slug only while the account is a live member of it. A provider
// never makes a membership here: a join link's own rule (JoinTeam) does, exactly as for a person who
// signed in with a password and pressed join.

// The join-link refusals a provider flow ends in (#error=), the words the JoinTeam RPC answers with.
// A dead link is KeyExpired, as a dead invite is.
const (
	KeyTeamReadOnly  = "team_read_only"
	KeyJoinQueueFull = "join_queue_full"
	KeyNoAccess      = "no_access"
	KeyConfirmEmail  = "confirm_email"
)

// OAuthTeam is the team a provider flow is started on, by its address: only a team a person may
// enter now (tenant.Status.Enterable — the hand-off's own set), at its live slug. Any other —
// pending, review, provisioning, deleted, a retired slug, never there — is tenant.ErrNotFound, so
// the start answers it exactly as an unknown address. The team card's own read
// (platformstore.EnterableTeamBySlug): one fresh query whatever the outcome, the directory cache
// untouched — a request with no sign-in neither learns from the cache nor drops a team's entry.
func (s *Service) OAuthTeam(ctx context.Context, slug string) (tenant.Team, error) {
	if err := s.usable(); err != nil {
		return tenant.Team{}, err
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if !cardSlug(slug) {
		return tenant.Team{}, tenant.ErrNotFound
	}
	team, ok, err := s.d.Store.EnterableTeamBySlug(ctx, slug)
	if err != nil {
		return tenant.Team{}, err
	}
	if !ok || !team.Status.Enterable() {
		return tenant.Team{}, tenant.ErrNotFound
	}
	return team, nil
}

// OAuthJoinLink checks a join link at the start of its provider flow, before anyone leaves for
// the provider: platformstore.ErrJoinLinkInvalid when it is not the team's live link.
func (s *Service) OAuthJoinLink(ctx context.Context, teamID int64, link string) error {
	if err := s.usable(); err != nil {
		return err
	}
	_, err := s.d.Store.JoinLinkInfo(ctx, teamID, strings.TrimSpace(link), s.pepper)
	return err
}

// CompleteProviderSignInOnTeam is a provider sign-in started on the address of team slug: the same
// rules as CompleteProviderSignIn, the code carrying the team (enter_team_slug for a live member, a
// plain sign-in on the site for anyone else). A slug that no longer answers is a plain sign-in.
func (s *Service) CompleteProviderSignInOnTeam(ctx context.Context, slug string, in platformstore.ProviderSignIn) (code, key string) {
	var teamID int64
	if team, err := s.OAuthTeam(ctx, slug); err == nil {
		teamID = team.ID
	} else if !errors.Is(err, tenant.ErrNotFound) {
		s.log(ctx, "provider sign-in team", err)
		return "", KeyTryAgain
	}
	code, _, key = s.completeProviderSignIn(ctx, in, teamID, "")
	return code, key
}

// JoinWithProvider is a provider sign-in started on a team's join link: the link is checked
// first (a dead one makes nothing, KeyExpired), the account is found or made by the provider's
// word under CompleteProviderSignIn's rules (termsVersion stored on a new one), then the account
// joins by the link under JoinTeam's rules and refusals (a refusal burns the code it made: no live
// code is left). state is already_member, joined or pending; the code carries the team, so a member
// enters it.
func (s *Service) JoinWithProvider(ctx context.Context, slug, link, termsVersion string, in platformstore.ProviderSignIn) (code, state, key string) {
	if s.usable() != nil {
		return "", "", KeyTryAgain
	}
	link = strings.TrimSpace(link)
	team, err := s.OAuthTeam(ctx, slug)
	if errors.Is(err, tenant.ErrNotFound) {
		return "", "", KeyExpired
	}
	if err != nil {
		s.log(ctx, "join with a provider: team", err)
		return "", "", KeyTryAgain
	}
	if s.schemaBehind(team) {
		return "", "", KeyTryAgain
	}
	// JoinTeam's own team rules, read before an account is made: a suspended team is read-only, one
	// still being set up (or awaiting review) has no live link.
	switch team.Status {
	case tenant.StatusActive:
	case tenant.StatusSuspended:
		return "", "", KeyTeamReadOnly
	default:
		return "", "", KeyExpired
	}
	if err := s.OAuthJoinLink(ctx, team.ID, link); errors.Is(err, platformstore.ErrJoinLinkInvalid) {
		return "", "", KeyExpired
	} else if err != nil {
		s.log(ctx, "join with a provider: link", err)
		return "", "", KeyTryAgain
	}
	ip := middleware.GetClientIP(ctx)
	if !s.joinIP.Allow(ip) {
		return "", "", KeyTryAgain
	}
	code, userID, key := s.completeProviderSignIn(ctx, in, team.ID, termsVersion)
	if key != "" {
		return "", "", key
	}
	if h := s.testHooks.joinAccountMade; h != nil {
		h()
	}
	res, err := s.d.Store.JoinTeam(ctx, platformstore.JoinDecisionParams{
		TeamID: team.ID, UserID: userID, Token: link, Pepper: s.pepper,
		IP: ip, Now: s.now(), RequestLink: s.joinRequestLink(team.Slug),
		Stage: s.stageLinkJoin(team), Enable: s.enableLinkJoin,
	})
	if err != nil {
		// The account stays (as after a Google sign-in on the site), its code does not: the join
		// was refused, so nothing signs in on its strength.
		if berr := s.d.Store.BurnSignInCode(ctx, HashToken(code), s.now()); berr != nil {
			s.log(ctx, "join with a provider: burn the sign-in code", berr)
		}
		return "", "", s.joinKey(ctx, err)
	}
	if res.EnablePending {
		slog.Default().WarnContext(ctx, "platformauth: provider link join completed, team row not enabled")
	}
	return code, string(res.State), ""
}

// joinKey is joinError's word for a provider flow's #error=.
func (s *Service) joinKey(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, platformstore.ErrJoinLinkInvalid):
		return KeyExpired
	case errors.Is(err, platformstore.ErrTeamReadOnly):
		return KeyTeamReadOnly
	case errors.Is(err, platformstore.ErrJoinConfirmEmail):
		return KeyConfirmEmail
	case errors.Is(err, platformstore.ErrResetPasswordFirst):
		// A team owner set the password (accounts-flow S2): Google proved the inbox but leaves the
		// mark, and the mark joins nothing outside its team; a reset by letter clears it.
		return KeyResetPasswordFirst
	case errors.Is(err, platformstore.ErrJoinQueueFull):
		return KeyJoinQueueFull
	case errors.Is(err, platformstore.ErrJoinRateLimited):
		return KeyTryAgain
	case errors.Is(err, platformstore.ErrJoinOperator), errors.Is(err, platformstore.ErrJoinDisabled):
		return KeyNoAccess
	}
	s.log(ctx, "join with a provider", err)
	return KeyTryAgain
}
