package admin

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/ratelimit"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An owner's password actions on a member of the calling team (accounts-flow S2):
// SendTeamMemberPasswordReset sends the «forgot password» letter, SetTeamMemberPassword sets the
// password at once. Both: teams mode on, the caller an owner (or an entered operator), the target
// an active member who is not the caller, the team active, at most memberPasswordCalls a caller per
// hour in this process (a cheap flood guard in front of the hashing) and at most
// platformstore.MemberPasswordPairCap actions of each kind by the team on one member per hour
// (counted in the control plane: every owner, every server, across restarts). Refusal words, the
// whole client contract: owner_only, not_member, self, no_email, other_team, bad_password,
// rate_limited, letter_cap, team_read_only, wrong_status, teams_off. The answers name nothing about
// other teams: other_team is the one word. The audit row is written by the store in the action's
// own transaction (platform_audit, the same database as the password).

const (
	memberPasswordWindow = time.Hour
	// memberPasswordCalls caps one caller's password actions (both kinds together) in one team per
	// hour. A reset letter is also under the address's own hourly cap of reset letters (letter_cap),
	// one place below it (platformauth.MaxOwnerResetLettersHr): the person's own «forgot password»
	// always goes, and invites to the address use up neither.
	memberPasswordCalls = 20
)

// MemberPasswordHooks finishes a committed SetTeamMemberPassword outside the control plane: the
// edge caches, the admin account cache and, for team #1, the tenant admins row (the auth server,
// SetMemberPasswordHooks in app.go).
type MemberPasswordHooks interface {
	MemberPasswordSet(ctx context.Context, handle, hash string, sids []string, teamOne bool)
}

// SetMemberPasswordHooks wires the hooks (teams mode on). Unwired, a set drops only the sessions
// from the edge cache.
func (s *Server) SetMemberPasswordHooks(h MemberPasswordHooks) { s.memberPasswordHooks = h }

// memberPasswordGuard is the per-caller hourly window of the two RPCs. A value field of Server with
// a lazy limiter, stoppable (StopRateLimiter), like enhanceTextGuard.
type memberPasswordGuard struct {
	mu      sync.Mutex
	hourly  *ratelimit.Limiter
	stopped bool
}

func (g *memberPasswordGuard) allow(key string) bool {
	g.mu.Lock()
	if g.hourly == nil {
		g.hourly = ratelimit.NewLimiter(memberPasswordWindow, memberPasswordCalls)
		if g.stopped {
			g.hourly.Stop()
		}
	}
	limiter := g.hourly
	g.mu.Unlock()
	return limiter.Allow(key)
}

func (g *memberPasswordGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
	if g.hourly != nil {
		g.hourly.Stop()
	}
}

// memberPasswordTarget resolves the caller and the member both RPCs act on, in the order the
// refusals are answered: teams_off, owner_only, not_member, self, rate_limited.
func (s *Server) memberPasswordTarget(ctx context.Context, username string) (peopleCtx, platformstore.ConsoleMember, error) {
	if !s.teamsOn() {
		return peopleCtx{}, platformstore.ConsoleMember{}, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return peopleCtx{}, platformstore.ConsoleMember{}, err
	}
	m, err := s.member(ctx, p, username)
	if err != nil {
		return peopleCtx{}, platformstore.ConsoleMember{}, err
	}
	if m.UserID == p.userID {
		return peopleCtx{}, platformstore.ConsoleMember{}, status.Error(codes.FailedPrecondition, "self")
	}
	if !s.memberPasswordRuns.allow(strconv.FormatInt(p.w.Team.ID, 10) + ":" + strconv.FormatInt(p.userID, 10)) {
		return peopleCtx{}, platformstore.ConsoleMember{}, status.Error(codes.ResourceExhausted, "rate_limited")
	}
	return p, m, nil
}

// SendTeamMemberPasswordReset sends a member the «forgot password» letter: the same token, link
// and code as RequestPasswordReset (platformauth.ResetLetter), its link carrying this team's
// address (#token=…&team=<slug>) so the reset page sends the member back here. Nothing changes
// until the member uses it; the member's sessions stay until then.
func (s *Server) SendTeamMemberPasswordReset(ctx context.Context, req *pb_admin.SendTeamMemberPasswordResetRequest) (*pb_admin.SendTeamMemberPasswordResetResponse, error) {
	p, m, err := s.memberPasswordTarget(ctx, req.GetUsername())
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	_, err = s.platform.store.SendMemberReset(ctx, platformstore.MemberPasswordParams{
		TeamID: p.w.Team.ID, UserID: m.UserID, Actor: p.actor(), Now: now,
		MaxPerHour: platformauth.MaxOwnerResetLettersHr,
		Letter:     platformauth.ResetLetter(s.platform.cfg, m.Email.String, p.w.Team.Slug, p.w.Team.Name, now),
		IP:         middleware.GetClientIP(ctx), Operator: p.w.Operator,
	})
	if err != nil {
		return nil, memberPasswordErr(ctx, "send reset", err)
	}
	return &pb_admin.SendTeamMemberPasswordResetResponse{}, nil
}

// SetTeamMemberPassword sets a member's password at once: new hash, credential generation + 1,
// every session of the member ended, the «password changed» letter (by the caller's name, in this
// team) when the member has an email, an audit row. Only for a member passwordSetAllowed lets
// through (in no other team, not an operator); otherwise other_team.
func (s *Server) SetTeamMemberPassword(ctx context.Context, req *pb_admin.SetTeamMemberPasswordRequest) (*pb_admin.SetTeamMemberPasswordResponse, error) {
	p, m, err := s.memberPasswordTarget(ctx, req.GetUsername())
	if err != nil {
		return nil, err
	}
	pw := req.GetNewPassword()
	if err := platformauth.CheckPassword(pw); err != nil {
		return nil, status.Error(codes.InvalidArgument, "bad_password")
	}
	if s.pwhash == nil {
		return nil, status.Error(codes.Internal, "internal error")
	}
	hash, err := s.pwhash.HashPassword(pw)
	if err != nil {
		slog.Default().ErrorContext(ctx, "member password: hash", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "internal error")
	}
	ch, err := s.platform.store.SetMemberPassword(ctx, platformstore.MemberPasswordParams{
		TeamID: p.w.Team.ID, UserID: m.UserID, Actor: p.actor(), Now: time.Now().UTC(),
		Hash: hash, From: s.inviteSigner(ctx, p), Link: s.teamHomeLink(p.w.Team.Slug),
		IP: middleware.GetClientIP(ctx), Operator: p.w.Operator,
	})
	if err != nil {
		return nil, memberPasswordErr(ctx, "set password", err)
	}
	if s.memberPasswordHooks != nil {
		s.memberPasswordHooks.MemberPasswordSet(ctx, ch.Handle, hash, ch.SIDs, ch.TeamOne)
	} else {
		s.dropSessions(ch.SIDs)
		s.invalidateAccountAuth(ch.Handle)
	}
	return &pb_admin.SetTeamMemberPasswordResponse{}, nil
}

// memberPasswordErr maps the store's refusals of the two RPCs; the rest as every people change.
func memberPasswordErr(ctx context.Context, op string, err error) error {
	switch {
	case errors.Is(err, platformstore.ErrMemberElsewhere):
		return status.Error(codes.FailedPrecondition, "other_team")
	case errors.Is(err, platformstore.ErrNoEmail):
		return status.Error(codes.FailedPrecondition, "no_email")
	case errors.Is(err, platformstore.ErrSelfTarget):
		return status.Error(codes.FailedPrecondition, "self")
	case errors.Is(err, platformstore.ErrMemberPasswordCap):
		return status.Error(codes.ResourceExhausted, "rate_limited")
	}
	return peopleErr(ctx, "member password: "+op, err)
}

// setPasswordFlags fills the people list's can_reset_password / can_set_password (members and out
// are the same members in the same order). Both need an owner (or operator) caller and a member
// who is not the caller and not guarded from them (creatorGuard: the team's creator, and every owner
// while a recorded creator is not live); reset needs an email, set needs passwordSetAllowed (one read for the
// whole list). A failed read leaves can_set_password false (the RPC re-checks under lock).
func (s *Server) setPasswordFlags(ctx context.Context, p peopleCtx, members []platformstore.ConsoleMember, out []*pb_admin.TeamMember) {
	if !p.owner || len(members) != len(out) {
		return
	}
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		if m.UserID != p.userID {
			ids = append(ids, m.UserID)
		}
	}
	settable, err := s.platform.store.PasswordSettable(ctx, p.w.Team.ID, ids)
	if err != nil {
		slog.Default().ErrorContext(ctx, "team members: password flags", slog.String("err", err.Error()))
	}
	for i, m := range members {
		if m.UserID == p.userID || creatorGuard(p, m) != nil {
			continue
		}
		out[i].CanResetPassword = m.Email.Valid && m.Email.String != ""
		out[i].CanSetPassword = settable[m.UserID]
	}
}
