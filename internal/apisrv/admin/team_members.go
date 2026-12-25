package admin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/teamsync"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// People of a team (teams §3 §8): members and invites live in the control plane; the team's own
// admins row follows each change (teamsync). Nothing here ever returns a row id.
const (
	roleOwner  = "owner"
	roleMember = "member"
	// InviteTTL: an invite link is good for 7 days.
	InviteTTL = 7 * 24 * time.Hour
	// inviteLettersPerHour caps letters to one address (every kind counts, resets included; a reset
	// counts reset letters only).
	inviteLettersPerHour = 3
	inviteRefLen         = 22
)

// SetSessionInvalidator wires the edge's session cache: a sid revoked by a member change is
// refused on the very next call. Called once at boot (teams mode only).
func (s *Server) SetSessionInvalidator(fn func(sid string)) {
	s.platform.invalidateSession = fn
}

// SetCredentialsInvalidator wires the edge's legacy credential-generation cache: a team #1 member
// whose role, rights or membership changed (the store advanced their credential_gen in the same
// transaction) has every legacy token refused on the very next call here, on other instances within
// the cache's TTL. Called once at boot (teams mode only).
func (s *Server) SetCredentialsInvalidator(fn func(handle string)) {
	s.platform.invalidateCredentials = fn
}

// InviteRef is the opaque handle of an invite: first 22 chars of base64url(HMAC-SHA256(pepper,
// "invite|"+id)). Computed on read; resolved by matching the team's open invites.
func InviteRef(pepper string, id int64) string {
	m := hmac.New(sha256.New, []byte(pepper))
	m.Write([]byte("invite|"))
	m.Write([]byte(strconv.FormatInt(id, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))[:inviteRefLen]
}

// JoinLinkToken is the public token of one team join-link generation.
func JoinLinkToken(pepper string, teamID, gen int64, nonce []byte) string {
	return platformstore.JoinLinkToken(pepper, teamID, gen, nonce)
}

// JoinRequestRef is the opaque handle of a pending team join request.
func JoinRequestRef(pepper string, id int64) string {
	return platformstore.JoinRequestRef(pepper, id)
}

// Grants a new member can start from: the sections they write in, of those the team has. nil =
// every section of the team's grantable set.
var (
	grantEverything []string
	// grantWorkshop is the people screen's "workshop" zone with the shared sections every member has
	// and dictionaries: no shop, no money (analytics, accounting).
	grantWorkshop = rbac.WorkshopSections
)

// newMemberGrant is the one place that says what a new member gets: an invite that names no rights
// and a join request approved by the link take it (DefaultInvitePermissions), and nothing else does.
// A role change grants it only to an owner made a member who had no sections before the promotion
// (invited straight as an owner): anyone else gets back the sections they had. Change the default
// here, in this one line.
var newMemberGrant = grantWorkshop

// DefaultInvitePermissions is a new member's grant (teams §3): write on every section of the team's
// grantable set (teamSections: every section whose feature is on for the team or is core, except
// accounts) that newMemberGrant names, in screen order. on is the team's switched-on features.
func DefaultInvitePermissions(on []feature.Key) []entity.AdminPermission {
	sections := teamSections(on)
	out := make([]entity.AdminPermission, 0, len(sections))
	for _, sec := range sections {
		if newMemberGrant != nil && !slices.Contains(newMemberGrant, sec.Key) {
			continue
		}
		out = append(out, entity.AdminPermission{Section: sec.Key, Access: entity.AccessWrite})
	}
	return out
}

func permissionsJSON(perms []entity.AdminPermission) ([]byte, error) {
	type row struct {
		Section string `json:"section"`
		Access  string `json:"access"`
	}
	rows := make([]row, 0, len(perms))
	for _, p := range perms {
		rows = append(rows, row{Section: p.Section, Access: string(p.Access)})
	}
	return json.Marshal(rows)
}

// peopleCtx is the caller of a members RPC in teams mode.
type peopleCtx struct {
	w      authsrv.Workspace
	userID int64
	handle string
	owner  bool
}

func (s *Server) teamsOn() bool { return s.platform.store != nil }

// actor is who the store re-checks inside each change's transaction.
func (p peopleCtx) actor() platformstore.Actor {
	return platformstore.Actor{UserID: p.userID, Operator: p.w.Operator}
}

// changer resolves the caller of a people change: every change (invite, resend, revoke, remove,
// role) is an owner's (or an entered operator's). The store re-checks it under lock.
func (s *Server) changer(ctx context.Context) (peopleCtx, error) {
	p, err := s.people(ctx)
	if err != nil {
		return peopleCtx{}, err
	}
	if !p.owner {
		return peopleCtx{}, status.Error(codes.PermissionDenied, "owner_only")
	}
	return p, nil
}

// people resolves the caller (teams mode on). An entered operator counts as an owner.
func (s *Server) people(ctx context.Context) (peopleCtx, error) {
	w, ok := authsrv.GetWorkspace(ctx)
	if !ok || w.Team.ID <= 0 {
		return peopleCtx{}, status.Error(codes.Unauthenticated, "unauthorized")
	}
	p := peopleCtx{w: w, userID: w.UserID, handle: authsrv.GetAdminUsername(ctx), owner: w.Role == roleOwner || w.Operator}
	if p.userID <= 0 {
		// A legacy team #1 token carries no platform user id: its handle is the platform handle.
		u, err := s.platform.store.UserByHandle(ctx, p.handle)
		if err != nil {
			if errors.Is(err, platformstore.ErrUserNotFound) {
				return peopleCtx{}, status.Error(codes.FailedPrecondition, "no_platform_account")
			}
			return peopleCtx{}, peopleErr(ctx, "caller", err)
		}
		p.userID = u.ID
	}
	return p, nil
}

// inviteSigner is the «invited by» of an invite letter (and the «by» of a password-set letter): the
// caller's first + last name only. No name, or a failed profile read, gives "" (an invite leaves the
// line out, a password-set letter names the team) — a letter never shows a login or handle.
func (s *Server) inviteSigner(ctx context.Context, p peopleCtx) string {
	prof, err := s.platform.store.Profile(ctx, p.userID)
	if err != nil {
		return ""
	}
	return platformstore.DisplayName(prof.FirstName, prof.LastName)
}

// creatorGuard: other owners never change a guarded member (role, rights, password or membership)
// — the team's creator, and while the recorded creator is no longer live every owner (fail closed
// until an operator records a new one). A team with no creator recorded guards nobody. The member themself and an entered operator may. The store
// re-checks role and removal in its transaction; rights are refused here, before anything is staged.
func creatorGuard(p peopleCtx, m platformstore.ConsoleMember) error {
	if m.UserID == p.userID || p.w.Operator {
		return nil
	}
	if m.Creator {
		return status.Error(codes.PermissionDenied, "creator")
	}
	if m.Guarded() {
		return status.Error(codes.PermissionDenied, "no_creator")
	}
	return nil
}

func peopleErr(ctx context.Context, op string, err error) error {
	switch {
	case errors.Is(err, platformstore.ErrTryAgain):
		// A deadlock victim three times over (the store retried it): the same request may go again.
		return status.Error(codes.Aborted, "try_again")
	case errors.Is(err, platformstore.ErrLastOwner):
		return status.Error(codes.FailedPrecondition, "last_owner")
	case errors.Is(err, platformstore.ErrCreatorTarget):
		return status.Error(codes.PermissionDenied, "creator")
	case errors.Is(err, platformstore.ErrNoCreator):
		return status.Error(codes.PermissionDenied, "no_creator")
	case errors.Is(err, platformstore.ErrNotOwner):
		return status.Error(codes.PermissionDenied, "owner_only")
	case errors.Is(err, platformstore.ErrNotMember), errors.Is(err, platformstore.ErrUserNotFound):
		return status.Error(codes.NotFound, "not_member")
	case errors.Is(err, platformstore.ErrInviteNotFound):
		return status.Error(codes.NotFound, "invite_not_found")
	case errors.Is(err, platformstore.ErrInviteExpired):
		return status.Error(codes.FailedPrecondition, "invite_expired")
	case errors.Is(err, platformstore.ErrAlreadyMember):
		return status.Error(codes.AlreadyExists, "already_member")
	case errors.Is(err, platformstore.ErrLetterCap):
		return status.Error(codes.ResourceExhausted, "letter_cap")
	case errors.Is(err, platformstore.ErrTeamLetterCap):
		return status.Error(codes.ResourceExhausted, "team_letter_cap")
	case errors.Is(err, platformstore.ErrRotateCap):
		return status.Error(codes.ResourceExhausted, "rotate_cap")
	case errors.Is(err, platformstore.ErrJoinLinkOff):
		return status.Error(codes.FailedPrecondition, "join_link_off")
	case errors.Is(err, platformstore.ErrJoinLinkInvalid):
		return status.Error(codes.NotFound, "request_not_found")
	case errors.Is(err, platformstore.ErrJoinRequestNotFound):
		return status.Error(codes.NotFound, "request_not_found")
	case errors.Is(err, platformstore.ErrJoinConfirmEmail), errors.Is(err, platformstore.ErrJoinDisabled),
		errors.Is(err, platformstore.ErrJoinOperator):
		return status.Error(codes.FailedPrecondition, "request_unavailable")
	case errors.Is(err, platformstore.ErrResetPasswordFirst):
		return status.Error(codes.FailedPrecondition, "reset_password_first")
	case errors.Is(err, platformstore.ErrTeamReadOnly):
		return status.Error(codes.FailedPrecondition, "team_read_only")
	case errors.Is(err, platformstore.ErrOwnerTarget):
		return status.Error(codes.FailedPrecondition, "owner_full")
	case errors.Is(err, platformstore.ErrWrongTeamStatus):
		return status.Error(codes.FailedPrecondition, "wrong_status")
	case errors.Is(err, platformstore.ErrTeamNotFound):
		return status.Error(codes.NotFound, "team_not_found")
	}
	slog.Default().ErrorContext(ctx, "team members: "+op, slog.String("err", err.Error()))
	return status.Error(codes.Internal, "internal error")
}

func errTeamsOff() error { return status.Error(codes.FailedPrecondition, "teams_off") }

func (s *Server) peopleAudit(ctx context.Context, p peopleCtx, action string, detail map[string]string) {
	if p.w.Operator {
		detail["operator"] = "true"
	}
	if err := s.platform.store.AuditAuth(ctx, p.userID, p.w.Team.ID, action, detail, middleware.GetClientIP(ctx)); err != nil {
		slog.Default().ErrorContext(ctx, "team members: audit "+action, slog.String("err", err.Error()))
	}
}

func (s *Server) inviteLink(slug, token string) string {
	return platformurl.Workspace(s.platform.cfg.BaseDomain, slug, platformurl.Path("join"), nil, url.Values{"token": {token}}.Encode())
}

// invitePB is an open invite as the screen shows it; a member invite's rights are those inside the
// team's grantable sections (an owner invite has none: an owner has everything).
func invitePB(pepper string, sections []rbac.SectionInfo, inv platformstore.TeamInvite, now time.Time) *pb_admin.TeamInvite {
	st := "pending"
	switch {
	case inv.Bounced: // its letter did not reach the address (X6); the fix is a new invite
		st = "bounced"
	case !inv.ExpiresAt.After(now):
		st = "expired"
	}
	out := &pb_admin.TeamInvite{
		InviteRef:   InviteRef(pepper, inv.ID),
		Email:       inv.Email,
		Role:        inv.Role,
		SentAt:      timestamppb.New(inv.SentAt),
		ExpiresAt:   timestamppb.New(inv.ExpiresAt),
		Status:      st,
		Name:        inv.Name,
		Permissions: []*pb_admin.AdminPermission{},
	}
	if inv.Role != roleOwner {
		// Stored by this server as JSON rows; unknown sections and levels are dropped as on accept.
		if _, perms, err := platformauth.InvitePermissions(inv.Permissions, inv.Role); err == nil {
			out.Permissions = grantsPB(sections, perms)
		}
	}
	return out
}

// accountsReadAccess is the gate ListTeamMembers had at the edge while it was rd(accounts), kept
// for teams mode off: a legacy token, a super, or accounts read. Fails closed without authz.
func accountsReadAccess(ctx context.Context) bool {
	az, ok := authsrv.GetAdminAuthz(ctx)
	if !ok {
		return false
	}
	if az.FullAccess() {
		return true
	}
	lvl, ok := az.Perms[rbac.SectionAccounts]
	return ok && lvl.Covers(entity.AccessRead)
}

// ListTeamMembers: the caller's team's active members (a member's grants inside the grantable set,
// none for an owner), open invites and the grantable set in screen order. It is on the rbac
// allowlist so a member can open the workspace screen. Teams mode off: team #1's admins rows (super
// → owner), no invites, behind the edge's old accounts-read gate with the edge's exact refusal, so
// prod answers as before.
func (s *Server) ListTeamMembers(ctx context.Context, _ *pb_admin.ListTeamMembersRequest) (*pb_admin.ListTeamMembersResponse, error) {
	me := authsrv.GetAdminUsername(ctx)
	if !s.teamsOn() {
		if !accountsReadAccess(ctx) {
			return nil, status.Errorf(codes.PermissionDenied, "insufficient permissions for %s", rbac.MethodPrefix+"ListTeamMembers")
		}
		accounts, err := s.repo.Admin().ListAccounts(ctx)
		if err != nil {
			return nil, peopleErr(ctx, "list accounts", err)
		}
		out := &pb_admin.ListTeamMembersResponse{Members: []*pb_admin.TeamMember{}, Invites: []*pb_admin.TeamInvite{}}
		for _, a := range accounts {
			if a.Disabled {
				continue
			}
			role := roleMember
			if a.IsSuper {
				role = roleOwner
			}
			out.Members = append(out.Members, &pb_admin.TeamMember{Username: a.Username, Role: role, You: a.Username == me})
		}
		return out, nil
	}
	p, err := s.people(ctx)
	if err != nil {
		return nil, err
	}
	members, err := s.platform.store.TeamMembers(ctx, p.w.Team.ID)
	if err != nil {
		return nil, peopleErr(ctx, "members", err)
	}
	// The list is on the allowlist, so the caller must be an active member of this team by the
	// identity the write handlers use (people: the token's user, or for a legacy team #1 token the
	// platform user of its handle) unless an entered operator. A legacy admin whose handle belongs to
	// a platform user outside the team is no member: the edge ran no membership check for it.
	if !p.w.Operator && !hasMember(members, p.userID) {
		return nil, status.Error(codes.PermissionDenied, "not_member")
	}
	invites, err := s.platform.store.OpenInvites(ctx, p.w.Team.ID)
	if err != nil {
		return nil, peopleErr(ctx, "invites", err)
	}
	requests, err := s.platform.store.PendingJoinRequests(ctx, p.w.Team.ID, time.Now().UTC())
	if err != nil {
		return nil, peopleErr(ctx, "join requests", err)
	}
	// Grants live in the team database's admins rows. A failed read fails the call: rights shown as
	// none would be saved back as none by the screen's next click (a full-set write).
	accounts, err := s.repo.Admin().ListAccounts(ctx)
	if err != nil {
		return nil, peopleErr(ctx, "list accounts", err)
	}
	grants := make(map[string][]entity.AdminPermission, len(accounts))
	for _, a := range accounts {
		grants[strings.ToLower(a.Username)] = a.Permissions
	}
	sections := teamSections(p.w.Features)
	now := time.Now().UTC()
	out := &pb_admin.ListTeamMembersResponse{
		Members:      make([]*pb_admin.TeamMember, 0, len(members)),
		Invites:      make([]*pb_admin.TeamInvite, 0, len(invites)),
		Sections:     sectionsPB(sections),
		JoinRequests: make([]*pb_admin.TeamJoinRequest, 0, len(requests)),
	}
	for _, m := range members {
		tm := &pb_admin.TeamMember{Username: m.Handle, Email: m.Email.String, Role: m.Role, You: m.Handle == me && !p.w.Operator,
			Permissions:    []*pb_admin.AdminPermission{},
			Name:           platformstore.DisplayName(m.FirstName, m.LastName),
			PublicUsername: m.Username(),
			AvatarUrl:      s.avatarURL(m.AvatarSHA.String),
			Creator:        m.Creator,
			Guarded:        m.Guarded(),
		}
		if m.Role != roleOwner {
			tm.Permissions = grantsPB(sections, grants[strings.ToLower(m.Handle)])
		}
		if m.LastSeenAt.Valid {
			tm.LastSeenAt = timestamppb.New(m.LastSeenAt.Time)
		}
		out.Members = append(out.Members, tm)
	}
	s.setPasswordFlags(ctx, p, members, out.Members)
	for _, inv := range invites {
		out.Invites = append(out.Invites, invitePB(s.platform.cfg.TokenPepper, sections, inv, now))
	}
	for _, req := range requests {
		out.JoinRequests = append(out.JoinRequests, &pb_admin.TeamJoinRequest{
			RequestRef: JoinRequestRef(s.platform.cfg.TokenPepper, req.ID),
			Email:      req.Email,
			Name:       platformstore.DisplayName(req.FirstName, req.LastName),
			CreatedAt:  timestamppb.New(req.CreatedAt),
		})
	}
	return out, nil
}

func (s *Server) teamJoinLink(slug string, l platformstore.TeamJoinLink) string {
	token := JoinLinkToken(s.platform.cfg.TokenPepper, l.TeamID, l.Gen, l.Nonce)
	return platformurl.Workspace(s.platform.cfg.BaseDomain, slug, platformurl.Path("join"), nil, url.Values{"link": {token}}.Encode())
}

func (s *Server) teamHomeLink(slug string) string {
	return platformurl.Workspace(s.platform.cfg.BaseDomain, slug, "/", nil, "")
}

// GetTeamJoinLink answers whether the team's join link is on and, while it is on, the link (the same
// value on every read until it is rotated or turned off and on again).
func (s *Server) GetTeamJoinLink(ctx context.Context, _ *pb_admin.GetTeamJoinLinkRequest) (*pb_admin.GetTeamJoinLinkResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	link, on, err := s.platform.store.JoinLinkState(ctx, platformstore.JoinLinkChange{
		TeamID: p.w.Team.ID, Actor: p.actor(), IP: middleware.GetClientIP(ctx), Now: time.Now().UTC().Truncate(time.Millisecond),
	})
	if err != nil {
		return nil, peopleErr(ctx, "get join link", err)
	}
	if !on {
		return &pb_admin.GetTeamJoinLinkResponse{}, nil
	}
	return &pb_admin.GetTeamJoinLinkResponse{Enabled: true, Link: s.teamJoinLink(p.w.Team.Slug, link)}, nil
}

// SetTeamJoinLinkEnabled turns the team's join link on (a new link) or off. Team admins only.
func (s *Server) SetTeamJoinLinkEnabled(ctx context.Context, req *pb_admin.SetTeamJoinLinkEnabledRequest) (*pb_admin.SetTeamJoinLinkEnabledResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	on := req.GetEnabled()
	link, err := s.platform.store.SetJoinLinkEnabled(ctx, platformstore.JoinLinkChange{
		TeamID: p.w.Team.ID, Actor: p.actor(), IP: middleware.GetClientIP(ctx), Now: time.Now().UTC().Truncate(time.Millisecond),
	}, on)
	if err != nil {
		return nil, peopleErr(ctx, "set join link", err)
	}
	if !on {
		return &pb_admin.SetTeamJoinLinkEnabledResponse{}, nil
	}
	return &pb_admin.SetTeamJoinLinkEnabledResponse{Enabled: true, Link: s.teamJoinLink(p.w.Team.Slug, link)}, nil
}

// RotateTeamJoinLink invalidates the old link and closes pending requests from older generations.
func (s *Server) RotateTeamJoinLink(ctx context.Context, _ *pb_admin.RotateTeamJoinLinkRequest) (*pb_admin.RotateTeamJoinLinkResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	link, err := s.platform.store.RotateJoinLink(ctx, platformstore.JoinLinkChange{
		TeamID: p.w.Team.ID, Actor: p.actor(), IP: middleware.GetClientIP(ctx), Now: time.Now().UTC().Truncate(time.Millisecond),
	})
	if err != nil {
		return nil, peopleErr(ctx, "rotate join link", err)
	}
	return &pb_admin.RotateTeamJoinLinkResponse{Link: s.teamJoinLink(p.w.Team.Slug, link)}, nil
}

func (s *Server) joinRequest(ctx context.Context, p peopleCtx, ref string, resumeApproved bool) (platformstore.PendingJoinRequest, error) {
	ref = strings.TrimSpace(ref)
	if len(ref) != inviteRefLen {
		return platformstore.PendingJoinRequest{}, status.Error(codes.NotFound, "request_not_found")
	}
	now := time.Now().UTC()
	requests, err := s.platform.store.PendingJoinRequests(ctx, p.w.Team.ID, now)
	if resumeApproved {
		requests, err = s.platform.store.JoinRequestsForApproval(ctx, p.w.Team.ID, now)
	}
	if err != nil {
		return platformstore.PendingJoinRequest{}, peopleErr(ctx, "join requests", err)
	}
	for _, req := range requests {
		if hmac.Equal([]byte(JoinRequestRef(s.platform.cfg.TokenPepper, req.ID)), []byte(ref)) {
			return req, nil
		}
	}
	return platformstore.PendingJoinRequest{}, status.Error(codes.NotFound, "request_not_found")
}

type joinRequestAdmins interface {
	StageJoin(context.Context, string, string, bool, []entity.AdminPermission) error
	FinishJoin(context.Context, string) (bool, error)
}

func (s *Server) stageJoinRequest(ctx context.Context, m platformstore.JoinMember, perms []entity.AdminPermission) error {
	// An owner is a super admin with no rows, the way MirrorRole writes one for SetTeamMemberRole.
	super := m.Role == roleOwner
	if super {
		perms = nil
	}
	admins, ok := s.repo.Admin().(joinRequestAdmins)
	if !ok {
		return errors.New("admin repository cannot stage team joins")
	}
	hash, err := platformauth.UnusableHash(s.pwhash)()
	if err != nil {
		return fmt.Errorf("join request hash: %w", err)
	}
	if err := admins.StageJoin(ctx, m.Handle, hash, super, perms); err != nil {
		return fmt.Errorf("stage join request: %w", err)
	}
	if s.invalidateAdminAuth != nil {
		s.invalidateAdminAuth(m.Handle)
	}
	return nil
}

func (s *Server) enableJoinRequest(ctx context.Context, m platformstore.JoinMember) (bool, error) {
	if _, ok, err := s.platform.store.Membership(ctx, m.UserID, m.TeamID); err != nil || !ok {
		return false, err
	}
	admins, ok := s.repo.Admin().(joinRequestAdmins)
	if !ok {
		return false, errors.New("admin repository cannot finish team joins")
	}
	finished, err := admins.FinishJoin(ctx, m.Handle)
	if s.invalidateAdminAuth != nil {
		s.invalidateAdminAuth(m.Handle)
	}
	if err != nil {
		return false, fmt.Errorf("finish join request: %w", err)
	}
	return finished, nil
}

// ApproveTeamJoinRequest uses the same four-step join as an invite, with the ordinary invite defaults.
func (s *Server) ApproveTeamJoinRequest(ctx context.Context, req *pb_admin.ApproveTeamJoinRequestRequest) (*pb_admin.ApproveTeamJoinRequestResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	// An approved request is always a member with the workshop grant (an owner is made by an invite
	// or a role change): any other role named is refused.
	if role := strings.ToLower(strings.TrimSpace(req.GetRole())); role != "" && role != roleMember {
		return nil, status.Error(codes.InvalidArgument, "bad_role")
	}
	pending, err := s.joinRequest(ctx, p, req.GetRequestRef(), true)
	if err != nil {
		return nil, err
	}
	perms := DefaultInvitePermissions(p.w.Features)
	raw, err := permissionsJSON(perms)
	if err != nil {
		return nil, peopleErr(ctx, "join permissions", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	res, err := s.platform.store.ApproveJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: p.w.Team.ID, RequestID: pending.ID, Actor: p.actor(), IP: middleware.GetClientIP(ctx), Now: now,
		Permissions: raw, ApprovedLink: s.teamHomeLink(p.w.Team.Slug),
		Stage: func(ctx context.Context, m platformstore.JoinMember) error {
			return s.stageJoinRequest(ctx, m, perms)
		},
		Enable: s.enableJoinRequest,
	})
	if err != nil {
		return nil, peopleErr(ctx, "approve join request", err)
	}
	if res.EnablePending {
		slog.Default().WarnContext(ctx, "team members: approved join row not enabled", slog.String("email", pending.Email))
	}
	return &pb_admin.ApproveTeamJoinRequestResponse{}, nil
}

func (s *Server) DeclineTeamJoinRequest(ctx context.Context, req *pb_admin.DeclineTeamJoinRequestRequest) (*pb_admin.DeclineTeamJoinRequestResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := s.joinRequest(ctx, p, req.GetRequestRef(), false)
	if err != nil {
		return nil, err
	}
	if err := s.platform.store.DeclineJoinRequest(ctx, platformstore.JoinRequestDecisionParams{
		TeamID: p.w.Team.ID, RequestID: pending.ID, Actor: p.actor(), IP: middleware.GetClientIP(ctx),
		Now: time.Now().UTC().Truncate(time.Millisecond),
	}); err != nil {
		return nil, peopleErr(ctx, "decline join request", err)
	}
	return &pb_admin.DeclineTeamJoinRequestResponse{}, nil
}

// InviteTeamMember invites an email into the caller's team. An open invite for the email (an
// expired one included) is re-used (its role updated, its permissions too when the request names
// rights, the old link dead) and re-sent. An active member of this team with that email is
// already_member; three letters an hour to one address is letter_cap.
func (s *Server) InviteTeamMember(ctx context.Context, req *pb_admin.InviteTeamMemberRequest) (*pb_admin.InviteTeamMemberResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	email, err := platformauth.NormalizeEmail(req.GetEmail())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "bad_email")
	}
	role := strings.ToLower(strings.TrimSpace(req.GetRole()))
	if role == "" {
		role = roleMember
	}
	if role != roleOwner && role != roleMember {
		return nil, status.Error(codes.InvalidArgument, "bad_role")
	}
	// The name the inviter typed (one box): it prefills the join sheet and seeds a new account's
	// first/last name. Stored as the display form of its split; empty keeps a re-invite's name.
	first, last, err := platformauth.SplitFullName(req.GetName())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "bad_name")
	}
	// Rights named by the request follow SetTeamMemberAccess's rule; none named = the team's default
	// for a new invite, and a re-invite of an open one keeps what it holds.
	grants := DefaultInvitePermissions(p.w.Features)
	named := len(req.GetPermissions()) > 0
	if named {
		if grants, err = teamGrants(teamSections(p.w.Features), req.GetPermissions()); err != nil {
			return nil, err
		}
	}
	perms, err := permissionsJSON(grants)
	if err != nil {
		return nil, peopleErr(ctx, "permissions", err)
	}
	token, hash, err := platformauth.NewToken()
	if err != nil {
		return nil, peopleErr(ctx, "token", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	from := s.inviteSigner(ctx, p)
	inv, err := s.platform.store.UpsertInvite(ctx, platformstore.InviteParams{
		TeamID: p.w.Team.ID, Email: email, Role: role, Permissions: perms, KeepPermissions: !named, TokenHash: hash,
		Name:      platformstore.DisplayName(first, last),
		ExpiresAt: now.Add(InviteTTL), Actor: p.actor(), Now: now, MaxPerHour: inviteLettersPerHour,
		TeamCap: s.platform.cfg.InviteTeamCap(),
		Letter: platformstore.Letter{
			To: email, Template: "invite", Link: s.inviteLink(p.w.Team.Slug, token),
			TeamName: p.w.Team.Name, Slug: p.w.Team.Slug, From: from,
		},
	})
	if err != nil {
		return nil, peopleErr(ctx, "invite", err)
	}
	detail := map[string]string{"email": email, "role": role}
	if named {
		detail["grants"] = grantsDetail(grants)
	}
	s.peopleAudit(ctx, p, "member_invite", detail)
	return &pb_admin.InviteTeamMemberResponse{Invite: invitePB(s.platform.cfg.TokenPepper, teamSections(p.w.Features), inv, now)}, nil
}

// openInvite resolves an invite_ref against the team's open invites.
func (s *Server) openInvite(ctx context.Context, p peopleCtx, ref string) (platformstore.TeamInvite, error) {
	ref = strings.TrimSpace(ref)
	if len(ref) != inviteRefLen {
		return platformstore.TeamInvite{}, status.Error(codes.NotFound, "invite_not_found")
	}
	invites, err := s.platform.store.OpenInvites(ctx, p.w.Team.ID)
	if err != nil {
		return platformstore.TeamInvite{}, peopleErr(ctx, "invites", err)
	}
	for _, inv := range invites {
		if hmac.Equal([]byte(InviteRef(s.platform.cfg.TokenPepper, inv.ID)), []byte(ref)) {
			return inv, nil
		}
	}
	return platformstore.TeamInvite{}, status.Error(codes.NotFound, "invite_not_found")
}

// RevokeTeamInvite cancels an open invite: its link dies.
func (s *Server) RevokeTeamInvite(ctx context.Context, req *pb_admin.RevokeTeamInviteRequest) (*pb_admin.RevokeTeamInviteResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	inv, err := s.openInvite(ctx, p, req.GetInviteRef())
	if err != nil {
		return nil, err
	}
	if err := s.platform.store.RevokeInvite(ctx, p.w.Team.ID, inv.ID, p.actor(), time.Now().UTC()); err != nil {
		return nil, peopleErr(ctx, "revoke invite", err)
	}
	s.peopleAudit(ctx, p, "member_invite_revoke", map[string]string{"email": inv.Email})
	return &pb_admin.RevokeTeamInviteResponse{}, nil
}

// SetTeamInviteAccess changes a pending invite's role and rights without a letter: the link, its
// expiry, the sender and the name stay. InviteTeamMember's rules: an owner or an entered operator,
// rights inside the team's grantable sections. The request is the whole new access: the role (""
// = member) and, for a member, the full set of rights (none = no section); an owner invite takes no
// rights (owner_full). Pending only: accepted or revoked → invite_not_found, expired →
// invite_expired (resend it first). A join already under way finishes with what is saved here: the
// accept stages the member's row again when the invite changed after it staged (AcceptInvite).
func (s *Server) SetTeamInviteAccess(ctx context.Context, req *pb_admin.SetTeamInviteAccessRequest) (*pb_admin.SetTeamInviteAccessResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	role := strings.ToLower(strings.TrimSpace(req.GetRole()))
	if role == "" {
		role = roleMember
	}
	if role != roleOwner && role != roleMember {
		return nil, status.Error(codes.InvalidArgument, "bad_role")
	}
	sections := teamSections(p.w.Features)
	var grants []entity.AdminPermission
	if role == roleOwner {
		if len(req.GetPermissions()) > 0 {
			return nil, status.Error(codes.InvalidArgument, "owner_full")
		}
	} else if grants, err = teamGrants(sections, req.GetPermissions()); err != nil {
		return nil, err
	}
	perms, err := permissionsJSON(grants)
	if err != nil {
		return nil, peopleErr(ctx, "permissions", err)
	}
	inv, err := s.openInvite(ctx, p, req.GetInviteRef())
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	out, err := s.platform.store.SetInviteAccess(ctx, platformstore.InviteAccessParams{
		TeamID: p.w.Team.ID, InviteID: inv.ID, Role: role, Permissions: perms, Actor: p.actor(), Now: now,
	})
	if err != nil {
		return nil, peopleErr(ctx, "invite access", err)
	}
	s.peopleAudit(ctx, p, "member_invite_access", map[string]string{"email": inv.Email, "role": role, "grants": grantsDetail(grants)})
	return &pb_admin.SetTeamInviteAccessResponse{Invite: invitePB(s.platform.cfg.TokenPepper, sections, out, now)}, nil
}

// ResendTeamInvite sends an open invite again with a new link (the old one dies) and a new expiry.
func (s *Server) ResendTeamInvite(ctx context.Context, req *pb_admin.ResendTeamInviteRequest) (*pb_admin.ResendTeamInviteResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	inv, err := s.openInvite(ctx, p, req.GetInviteRef())
	if err != nil {
		return nil, err
	}
	token, hash, err := platformauth.NewToken()
	if err != nil {
		return nil, peopleErr(ctx, "token", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	link := s.inviteLink(p.w.Team.Slug, token)
	from := s.inviteSigner(ctx, p)
	if err := s.platform.store.ResendInvite(ctx, platformstore.ResendParams{
		TeamID: p.w.Team.ID, InviteID: inv.ID, Actor: p.actor(), TokenHash: hash, ExpiresAt: now.Add(InviteTTL),
		Now: now, MaxPerHour: inviteLettersPerHour, TeamCap: s.platform.cfg.InviteTeamCap(),
		Letter: func(platformstore.TeamInvite) platformstore.Letter {
			return platformstore.Letter{Template: "invite", Link: link, TeamName: p.w.Team.Name, Slug: p.w.Team.Slug, From: from}
		},
	}); err != nil {
		return nil, peopleErr(ctx, "resend invite", err)
	}
	s.peopleAudit(ctx, p, "member_invite_resend", map[string]string{"email": inv.Email})
	return &pb_admin.ResendTeamInviteResponse{}, nil
}

// hasMember reports whether the platform user uid is among the team's active members.
func hasMember(members []platformstore.ConsoleMember, uid int64) bool {
	for _, m := range members {
		if uid > 0 && m.UserID == uid {
			return true
		}
	}
	return false
}

// member finds an active member of the caller's team by handle.
func (s *Server) member(ctx context.Context, p peopleCtx, username string) (platformstore.ConsoleMember, error) {
	username = strings.TrimSpace(username)
	members, err := s.platform.store.TeamMembers(ctx, p.w.Team.ID)
	if err != nil {
		return platformstore.ConsoleMember{}, peopleErr(ctx, "members", err)
	}
	for _, m := range members {
		if strings.EqualFold(m.Handle, username) {
			return m, nil
		}
	}
	return platformstore.ConsoleMember{}, status.Error(codes.NotFound, "not_member")
}

// dropSessions refuses the revoked sids at the edge on the next call (the control plane already
// revoked them in the member change's transaction).
func (s *Server) dropSessions(sids []string) {
	if s.platform.invalidateSession == nil {
		return
	}
	for _, sid := range sids {
		s.platform.invalidateSession(sid)
	}
}

// dropChange refuses at the edge what a member change ended in its transaction: the revoked sids
// and, for a team #1 member, the legacy tokens of the old credential generation (they carry no
// session, so the cached generation is dropped by handle).
func (s *Server) dropChange(ch platformstore.MemberChange) {
	s.dropSessions(ch.RevokedSessions)
	if s.platform.invalidateCredentials != nil && ch.Handle != "" {
		s.platform.invalidateCredentials(ch.Handle)
	}
}

// mirrorOwners are the team's active owners (other than target) whose admins row in the team
// database is confirmed super and enabled: only they count as the owner left behind when an owner
// is demoted or removed.
func (s *Server) mirrorOwners(ctx context.Context, p peopleCtx, target string) ([]int64, error) {
	members, err := s.platform.store.TeamMembers(ctx, p.w.Team.ID)
	if err != nil {
		return nil, peopleErr(ctx, "members", err)
	}
	var out []int64
	for _, m := range members {
		if m.Role != roleOwner || !m.Live || strings.EqualFold(m.Handle, target) {
			continue
		}
		acc, err := s.repo.Admin().GetAdminByUsername(ctx, m.Handle)
		if err != nil || acc == nil || !acc.IsSuper || acc.Disabled {
			continue
		}
		out = append(out, m.UserID)
	}
	return out, nil
}

// change builds the store's member change for target: the confirmed owners are read by the store
// under the team lock, right before an owner is demoted or removed.
func (s *Server) change(_ context.Context, p peopleCtx, m platformstore.ConsoleMember) (platformstore.MemberChangeParams, error) {
	return platformstore.MemberChangeParams{
		TeamID: p.w.Team.ID, UserID: m.UserID, Actor: p.actor(), Now: time.Now().UTC(),
		MirrorOwners: func(ctx context.Context) ([]int64, error) { return s.mirrorOwners(ctx, p, m.Handle) },
	}, nil
}

// RemoveTeamMember removes a member (owner only): membership removed and their team sessions
// revoked in one transaction, their admins row disabled, the edge cache dropped. Never the last
// working owner.
func (s *Server) RemoveTeamMember(ctx context.Context, req *pb_admin.RemoveTeamMemberRequest) (*pb_admin.RemoveTeamMemberResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	m, err := s.member(ctx, p, req.GetUsername())
	if err != nil {
		return nil, err
	}
	if err := creatorGuard(p, m); err != nil {
		return nil, err
	}
	if err := s.removeMember(ctx, p, m); err != nil {
		return nil, err
	}
	return &pb_admin.RemoveTeamMemberResponse{}, nil
}

// removeMember removes member m (p is a changer, creatorGuard passed): membership removed and team
// sessions revoked in one transaction, the admins row disabled, the edge cache dropped, audited.
func (s *Server) removeMember(ctx context.Context, p peopleCtx, m platformstore.ConsoleMember) error {
	params, err := s.change(ctx, p, m)
	if err != nil {
		return err
	}
	ch, err := s.platform.store.RemoveMember(ctx, params)
	if err != nil {
		return peopleErr(ctx, "remove member", err)
	}
	s.dropChange(ch)
	// Membership and sessions are already gone (the edge refuses them); the admins row is the
	// team database's mirror, so a failure here is logged, not returned.
	if err := teamsync.DisableAdmin(ctx, s.repo.Admin(), ch.Handle); err != nil {
		slog.Default().ErrorContext(ctx, "team members: disable admin", slog.String("err", err.Error()))
	}
	s.invalidateAccountAuth(ch.Handle)
	s.peopleAudit(ctx, p, "member_remove", map[string]string{"handle": ch.Handle})
	return nil
}

// LeaveTeam removes the caller's own membership of the calling team (the profile's `leave`,
// accounts-flow P): any member, as RemoveTeamMember does for an owner — sessions in the team
// revoked, the admins row disabled. Refused: last_owner (the last working owner hands the team over
// first), not_member (an entered operator is not a member).
func (s *Server) LeaveTeam(ctx context.Context, _ *pb_admin.LeaveTeamRequest) (*pb_admin.LeaveTeamResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	p, err := s.people(ctx)
	if err != nil {
		return nil, err
	}
	if p.w.Operator {
		return nil, status.Error(codes.NotFound, "not_member")
	}
	members, err := s.platform.store.TeamMembers(ctx, p.w.Team.ID)
	if err != nil {
		return nil, peopleErr(ctx, "members", err)
	}
	var me *platformstore.ConsoleMember
	for i := range members {
		if members[i].UserID == p.userID {
			me = &members[i]
			break
		}
	}
	if me == nil {
		return s.finishLeave(ctx, p)
	}
	params, err := s.change(ctx, p, *me)
	if err != nil {
		return nil, err
	}
	ch, err := s.platform.store.LeaveTeam(ctx, params)
	if err != nil {
		return nil, peopleErr(ctx, "leave team", err)
	}
	// As a removal: the revoked sids, the old team #1 credential generation and the account's auth
	// cache are dropped on this instance before the admins row write, which may fail.
	s.dropChange(ch)
	s.invalidateAccountAuth(ch.Handle)
	// Fail closed: a team #1 token without a session is checked against this admins row only, so
	// the leave is not done while the row works. The membership is gone already: the call answers
	// the error.
	if err := teamsync.DisableAdmin(ctx, s.repo.Admin(), ch.Handle); err != nil {
		return nil, peopleErr(ctx, "leave team: disable admin", err)
	}
	s.peopleAudit(ctx, p, "member_leave", map[string]string{"handle": ch.Handle})
	return &pb_admin.LeaveTeamResponse{}, nil
}

// finishLeave answers LeaveTeam for a caller who is no longer a member: an admins row still working
// in the team database is disabled; otherwise not_member. A failed leave is not promised to finish
// on a repeat (the caller may not reach this path again).
func (s *Server) finishLeave(ctx context.Context, p peopleCtx) (*pb_admin.LeaveTeamResponse, error) {
	handle := strings.TrimSpace(p.handle)
	if handle == "" {
		return nil, status.Error(codes.NotFound, "not_member")
	}
	cur, err := s.repo.Admin().GetAdminByUsername(ctx, handle)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (cur == nil || cur.Disabled)) {
		return nil, status.Error(codes.NotFound, "not_member")
	}
	if err != nil {
		return nil, peopleErr(ctx, "leave team: read admin", err)
	}
	if err := teamsync.DisableAdmin(ctx, s.repo.Admin(), handle); err != nil {
		return nil, peopleErr(ctx, "leave team: disable admin", err)
	}
	s.peopleAudit(ctx, p, "member_leave", map[string]string{"handle": handle, "finished": "true"})
	return &pb_admin.LeaveTeamResponse{}, nil
}

// SetTeamMemberRole changes a member's role (owner only). Never leaves the team without a working
// owner. The member's team sessions are revoked so the new claims apply on the next sign-in. The
// team-side admins row takes the role after the control plane: a call with the role the member
// already has writes the super flag again, so a retry after a failed mirror repairs it. It never
// enables the row and never writes rights.
func (s *Server) SetTeamMemberRole(ctx context.Context, req *pb_admin.SetTeamMemberRoleRequest) (*pb_admin.SetTeamMemberRoleResponse, error) {
	if !s.teamsOn() {
		return nil, errTeamsOff()
	}
	role := strings.ToLower(strings.TrimSpace(req.GetRole()))
	if role != roleOwner && role != roleMember {
		return nil, status.Error(codes.InvalidArgument, "bad_role")
	}
	p, err := s.changer(ctx)
	if err != nil {
		return nil, err
	}
	m, err := s.member(ctx, p, req.GetUsername())
	if err != nil {
		return nil, err
	}
	if err := creatorGuard(p, m); err != nil {
		return nil, err
	}
	if err := s.setRole(ctx, p, m, role); err != nil {
		return nil, err
	}
	return &pb_admin.SetTeamMemberRoleResponse{}, nil
}

// settleTries bounds settleRole's re-mirror loop: each extra round needs another role change landing
// between this request's mirror write and its re-read.
const settleTries = 4

// settleRole mirrors role into handle's admins row and then reads the control plane again: a role
// change that committed after this request's own (its mirror write may land before or after this
// one) leaves the row on the role the plane holds now, so it is mirrored again and re-read, until the
// row and the plane agree. Whatever the order of two role writes, the last one to write the row
// re-reads after its write, so the row ends on the plane's role. A target no longer a member has the
// row disabled. Out of tries or a failed read is an internal error, never silence.
//
// The new member's grant (fallback) goes with this request's own write only: a later round undoes a
// stale write, and the super flag it found there is that stale write's, not a real admin's, so a
// person with no sections stays with none.
func (s *Server) settleRole(ctx context.Context, handle, role string, fallback []entity.AdminPermission, plane accessPlane) error {
	internal := func(op string, err error) error {
		slog.Default().ErrorContext(ctx, "team members: "+op, slog.String("err", err.Error()))
		return status.Error(codes.Internal, "internal error")
	}
	for range settleTries {
		err := teamsync.MirrorRole(ctx, s.repo.Admin(), handle, role == roleOwner, fallback)
		fallback = nil
		s.invalidateAccountAuth(handle)
		if err != nil {
			return internal("mirror role", err)
		}
		now, member, err := plane.role()
		if err != nil {
			return internal("membership re-read", err)
		}
		if !member {
			if err := teamsync.DisableAdmin(ctx, s.repo.Admin(), handle); err != nil {
				slog.Default().ErrorContext(ctx, "team members: re-disable", slog.String("err", err.Error()))
			}
			s.invalidateAccountAuth(handle)
			return nil
		}
		if now == role {
			return nil
		}
		role = now
	}
	return internal("role settle", errors.New("the role kept changing"))
}

// setRole sets member m's role (p is a changer, creatorGuard passed): the control plane (never the
// last working owner; sessions revoked), then the admins row, audited when the role changed.
func (s *Server) setRole(ctx context.Context, p peopleCtx, m platformstore.ConsoleMember, role string) error {
	params, err := s.change(ctx, p, m)
	if err != nil {
		return err
	}
	ch, err := s.platform.store.SetMemberRole(ctx, params, role)
	if err != nil {
		return peopleErr(ctx, "set role", err)
	}
	s.dropChange(ch)
	// The admins row takes the role (teamsync.MirrorRole): a promotion keeps the member's sections
	// behind the super flag, a step down gives them back (or the new member's grant when there were
	// none), and the row is never turned on here, so a row an access write staged, a removal or a
	// manual disable turned off stays off.
	if err := s.settleRole(ctx, ch.Handle, role, DefaultInvitePermissions(p.w.Features), s.memberPlane(ctx, p, m)); err != nil {
		return err
	}
	// After the last write: a token swapped while the role and its mirror were moving dies and swaps
	// again for the settled rights (RefreshTeamSession, D1).
	again, err := s.platform.store.RevokeRightsSessions(ctx, m.UserID, p.w.Team.ID, time.Now().UTC())
	if err != nil {
		return peopleErr(ctx, "revoke sessions", err)
	}
	s.dropChange(again)
	if m.Role != role {
		s.peopleAudit(ctx, p, "member_role", map[string]string{"handle": ch.Handle, "role": role})
	}
	return nil
}
