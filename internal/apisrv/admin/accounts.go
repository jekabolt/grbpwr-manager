package admin

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/apisrv/apierr"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth/teamlogo"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// minAdminPasswordLen is the minimum length for a password set through the admin
// account-management RPCs. The master-password bootstrap path is unaffected.
const minAdminPasswordLen = 8

const superAccountManageRefusal = "only a super admin may manage a super account"

// GetCurrentAccount returns the calling account's effective authorization (what
// its token grants), for the admin panel to decide which sections to render. It
// reflects the token, not the database, so a permission change only shows up
// after the account logs in again — consistent with how enforcement works.
//
// ПРАВА — ИЗ ТОКЕНА, СПЕЦИАЛЬНОСТИ — ИЗ БАЗЫ, И ЭТО НЕ НЕПОСЛЕДОВАТЕЛЬНОСТЬ. Права здесь обязаны
// совпадать с тем, что применяет интерсептор, а применяет он токен: ответ «у тебя есть секция»,
// расходящийся с отказом на первом же запросе в неё, хуже устаревшего. Специальность не применяет
// никто — это самоописание, его правит сам человек через SetAccountSpecialties, и в токене его нет
// вовсе. Собрать его «из токена» невозможно, поэтому поле раньше ВСЕГДА приезжало пустым: клиент
// обошёл это чтением себя из ListAdmins, но следующий экран, который поверил бы пустоте, сохранил
// бы её обратно — SetAccountSpecialties это полная замена набора.
func (s *Server) GetCurrentAccount(ctx context.Context, _ *pb_admin.GetCurrentAccountRequest) (*pb_admin.GetCurrentAccountResponse, error) {
	username := authsrv.GetAdminUsername(ctx)
	acc := &pb_admin.AdminAccount{Username: username}
	authz, ok := authsrv.GetAdminAuthz(ctx)
	switch {
	case ok && authz.FullAccess():
		acc.IsSuper = true
	case ok:
		// Scoped account (or, defensively, missing authz): expose only granted sections.
		acc.Permissions = permsToProto(authz.Perms)
	}
	acc.Specialties = s.currentAccountSpecialties(ctx, username)
	if d, ok := s.directory(ctx, []string{username})[username]; ok {
		withDisplay(acc, d)
	}
	return &pb_admin.GetCurrentAccountResponse{Account: acc, Workspace: s.workspaceToProto(ctx)}, nil
}

// workspaceToProto is the team the call runs in, as the admin chain resolved it (teams §6): slug,
// name, role, the feature keys that are on, read-only when the team is suspended, and the team's
// logo URL (teams O §11, §14: filled, though the top bar does not draw it; "" without a logo, with
// teams mode off, or when the control plane cannot be read), and its brand data (teams W: nil with
// teams mode off, {first_team, unavailable} when the control plane cannot be read, empty values when
// the team has none). nil outside the chain (an in-process caller).
func (s *Server) workspaceToProto(ctx context.Context) *pb_admin.Workspace {
	w, ok := authsrv.GetWorkspace(ctx)
	if !ok {
		return nil
	}
	features := make([]string, 0, len(w.Features))
	for _, k := range w.Features {
		features = append(features, string(k))
	}
	return &pb_admin.Workspace{
		Slug:        w.Team.Slug,
		Name:        w.Team.Name,
		Role:        w.Role,
		Features:    features,
		ReadOnly:    w.ReadOnly,
		LogoUrl:     s.teamLogoURL(ctx, w.Team.ID, w.Team.Slug),
		Brand:       s.teamBrand(ctx, w.Team.ID),
		EntryNeeded: s.entryNeeded(ctx, w),
	}
}

// teamLogoURL is the public URL of a team's logo with its version; "" when it has none or with teams
// mode off. A read error leaves it empty (logged): the panel must not go dark over a picture.
func (s *Server) teamLogoURL(ctx context.Context, teamID int64, slug string) string {
	if s.platform.store == nil || teamID <= 0 || slug == "" {
		return ""
	}
	sha, err := s.platform.store.TeamLogoSHA(ctx, teamID)
	if err != nil {
		slog.Default().WarnContext(ctx, "team logo", slog.String("err", err.Error()))
		return ""
	}
	return teamlogo.URL(s.platform.cfg.APIBase(), slug, sha)
}

// currentAccountSpecialties reads the caller's own specialties, and ONLY them.
//
// ЧИТАЕМ ЦЕЛУЮ УЧЁТКУ, А БЕРЁМ ОДНО ПОЛЕ, потому что более узкого чтения в dependency.Admin нет, а
// две оставшиеся возможности хуже: ListAdminRefs поднял бы весь список людей ради одной строки (и
// отключённый аккаунт с ещё живым токеном увидел бы у себя пустоту — ровно ту ложь, которую здесь
// чинят), а собственный метод стора потребовал бы правки интерфейса. Права и is_super из
// прочитанного НЕ БЕРУТСЯ намеренно: они выше собраны из токена, и подмешать сюда базу значило бы
// нарисовать панели секции, в которые интерсептор не пустит.
//
// ЦЕНА. Вызов частый (панель дёргает его на загрузке), плата — три маленьких запроса по
// первичному/уникальному ключу вместо нуля. Это меньше, чем один рендер пикера людей, который
// каждый экран и так делает.
//
// ОШИБКУ ЧТЕНИЯ НЕ ПОДНИМАЕМ В ОТВЕТ: этот RPC решает, какие секции панели вообще рисовать, и
// уронить его из-за подписи значило бы погасить панель целиком. Отдаём аккаунт без специальностей —
// но, в отличие от прежней структурной пустоты, это состояние ВИДНО в логе.
func (s *Server) currentAccountSpecialties(ctx context.Context, username string) []string {
	if username == "" {
		// Контекст мимо интерсептора: искать в базе нечего, и лезть туда с пустым именем —
		// значит спрашивать про аккаунт, которого нет.
		return nil
	}
	account, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read own specialties for the current account",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil
	}
	return account.Specialties
}

// ListAccountSections returns the catalog of grantable sections for the UI's
// permission picker.
func (s *Server) ListAccountSections(_ context.Context, _ *pb_admin.ListAccountSectionsRequest) (*pb_admin.ListAccountSectionsResponse, error) {
	sections := rbac.Sections()
	out := make([]*pb_admin.AdminSectionInfo, 0, len(sections))
	for _, s := range sections {
		out = append(out, &pb_admin.AdminSectionInfo{Key: s.Key, Title: s.Title, Description: s.Description})
	}
	return &pb_admin.ListAccountSectionsResponse{Sections: out}, nil
}

// ListAccounts returns every admin account with its permissions.
func (s *Server) ListAccounts(ctx context.Context, _ *pb_admin.ListAccountsRequest) (*pb_admin.ListAccountsResponse, error) {
	accounts, err := s.repo.Admin().ListAccounts(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to list admin accounts", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to list accounts")
	}
	handles := make([]string, 0, len(accounts))
	for i := range accounts {
		handles = append(handles, accounts[i].Username)
	}
	dir := s.directory(ctx, handles)
	out := make([]*pb_admin.AdminAccount, 0, len(accounts))
	for i := range accounts {
		acc := toProtoAccount(&accounts[i])
		if d, ok := dir[accounts[i].Username]; ok {
			withDisplay(acc, d)
		}
		out = append(out, acc)
	}
	return &pb_admin.ListAccountsResponse{Accounts: out}, nil
}

// CreateAccount creates a scoped or super admin account.
//
// Only a full-access caller may create a SUPER account (security audit P1 #2): the interceptor lets
// any accounts:write holder in, and a super account is everything accounts:write is not — it passes
// every section gate, and it alone may call the super-only methods (the AI providers panel). The
// check sits before any validation or store call, so the refusal does not depend on the rest of the
// request.
//
// The AI ledger's pseudo-actors (entity.AIActorSystem, AIActorUnknown) are refused as a username
// (REVIEW-FIXD P2 #1): the ledger books every background or unattributed call under those words, so
// an account carrying one would share a spend line with calls nobody on it made. The ledger INSERT
// never resolves the words to an id either; this closes the door such an account would come in by.
func (s *Server) CreateAccount(ctx context.Context, req *pb_admin.CreateAccountRequest) (*pb_admin.CreateAccountResponse, error) {
	if az, _ := authsrv.GetAdminAuthz(ctx); req.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, "only a super admin may grant super access")
	}
	// Teams mode: an owner's (or an entered operator's) only, as an invite is. Team #1's account is
	// then created or linked straight into the team (LinkTeamOneAccount), without an invite.
	if s.teamsOn() {
		if _, _, err := s.teamAccount(ctx, ""); err != nil {
			return nil, err
		}
	}
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	if entity.AIActorIsReserved(username) {
		return nil, apierr.Invalid(entity.NewFieldViolation("username", "reserved", "",
			"this name is reserved for system activity"))
	}
	if len(req.Password) < minAdminPasswordLen {
		return nil, status.Errorf(codes.InvalidArgument, "password must be at least %d characters", minAdminPasswordLen)
	}
	perms, err := toEntityPermissions(req.IsSuper, req.Permissions)
	if err != nil {
		return nil, err
	}
	pwHash, err := s.pwhash.HashPassword(req.Password)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to hash password", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to create account")
	}
	// Teams mode, team #1: the control-plane account first (created, or linked when team #1 already
	// has it; refused when the handle is someone else's on the platform). An existing admins row is
	// refused before that, so creating a duplicate never resets the existing account's password.
	if creds := s.teamOneCredentials(ctx); creds != nil {
		_, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
		switch {
		case err == nil:
			return nil, status.Errorf(codes.AlreadyExists, "account %q already exists", username)
		case !errors.Is(err, sql.ErrNoRows):
			slog.Default().ErrorContext(ctx, "failed to look up admin account",
				slog.String("username", username), slog.String("err", err.Error()))
			return nil, status.Error(codes.Internal, "failed to create account")
		}
		if _, err := creds.LinkTeamOneAccount(ctx, username, pwHash, req.IsSuper); err != nil {
			return nil, err
		}
	}
	if err := s.repo.Admin().AddAccount(ctx, username, pwHash, req.IsSuper, perms); err != nil {
		slog.Default().ErrorContext(ctx, "failed to add admin account",
			slog.String("username", username), slog.String("err", err.Error()))
		// A duplicate username violates the unique key; surface it as AlreadyExists.
		if strings.Contains(err.Error(), "Duplicate") {
			return nil, status.Errorf(codes.AlreadyExists, "account %q already exists", username)
		}
		return nil, status.Error(codes.Internal, "failed to create account")
	}
	s.invalidateAccountAuth(username)
	account, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to reload created account", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "account created but could not be read back")
	}
	return &pb_admin.CreateAccountResponse{Account: toProtoAccount(account)}, nil
}

// UpdateAccountPermissions replaces an account's super flag and permission set.
//
// is_super=true is accepted only from a full-access caller (security audit P1 #2: an accounts:write
// holder sent it for their OWN username and came back a super after the next login). The current
// account is also loaded before any write so a scoped caller cannot edit or demote an existing super.
// ensureNotLastSuper below is a different guard (against demoting the last super) and stays as is.
func (s *Server) UpdateAccountPermissions(ctx context.Context, req *pb_admin.UpdateAccountPermissionsRequest) (*pb_admin.UpdateAccountPermissionsResponse, error) {
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	// Teams mode: the team screen's rules and, for a member, its write path (accounts_team.go).
	var tp peopleCtx
	var member *platformstore.ConsoleMember
	if s.teamsOn() {
		var err error
		if tp, member, err = s.teamAccount(ctx, username); err != nil {
			return nil, err
		}
	}
	current, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	az, _ := authsrv.GetAdminAuthz(ctx)
	if current.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, superAccountManageRefusal)
	}
	if req.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, "only a super admin may grant super access")
	}
	perms, err := toEntityPermissions(req.IsSuper, req.Permissions)
	if err != nil {
		return nil, err
	}
	if member != nil {
		if err := s.updateMemberAccount(ctx, tp, *member, req.IsSuper, perms); err != nil {
			return nil, err
		}
		return s.accountReply(ctx, username)
	}
	// Demoting the last remaining super-admin would leave nobody able to manage
	// accounts; block it.
	refusal, err := s.guardAccount(ctx, tp, username, true, func() error {
		// The target's super flag as it stands under the guard (Codex on #183, finding 6): a
		// promotion that landed after the read above is seen here.
		fresh, err := s.guardedTarget(ctx, username, az)
		if err != nil {
			return err
		}
		if fresh.IsSuper && !req.IsSuper {
			if err := s.keepWorkingSuper(ctx, tp, username); err != nil {
				return err
			}
		}
		return s.repo.Admin().SetAccountPermissions(ctx, username, req.IsSuper, perms)
	})
	if refusal != nil {
		return nil, refusal
	}
	if isStatus(err) {
		return nil, err
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to update admin permissions",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to update permissions")
	}
	account, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Error(codes.Internal, "permissions updated but account could not be read back")
	}
	return &pb_admin.UpdateAccountPermissionsResponse{Account: toProtoAccount(account)}, nil
}

// SetAccountDisabled enables or disables an account.
func (s *Server) SetAccountDisabled(ctx context.Context, req *pb_admin.SetAccountDisabledRequest) (*pb_admin.SetAccountDisabledResponse, error) {
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	// Teams mode: the team screen's rules before the write and again under its lock (accounts_team.go);
	// enabling a person whose membership is no longer active is refused. A disabled row is refused at
	// the edge on every call, so its sessions are dead without a revoke.
	var tp peopleCtx
	if s.teamsOn() {
		var err error
		if tp, _, err = s.teamAccount(ctx, username); err != nil {
			return nil, err
		}
	}
	current, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	az, _ := authsrv.GetAdminAuthz(ctx)
	if current.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, superAccountManageRefusal)
	}
	refusal, err := s.guardAccount(ctx, tp, username, !req.Disabled, func() error {
		fresh, err := s.guardedTarget(ctx, username, az)
		if err != nil {
			return err
		}
		if req.Disabled && fresh.IsSuper {
			if err := s.keepWorkingSuper(ctx, tp, username); err != nil {
				return err
			}
		}
		return s.repo.Admin().SetAccountDisabled(ctx, username, req.Disabled)
	})
	if refusal != nil {
		return nil, refusal
	}
	if isStatus(err) {
		return nil, err
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to set account disabled",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to update account")
	}
	s.invalidateAccountAuth(username)
	return &pb_admin.SetAccountDisabledResponse{}, nil
}

// ResetAccountPassword sets a new password for an account.
func (s *Server) ResetAccountPassword(ctx context.Context, req *pb_admin.ResetAccountPasswordRequest) (*pb_admin.ResetAccountPasswordResponse, error) {
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	if len(req.NewPassword) < minAdminPasswordLen {
		return nil, status.Errorf(codes.InvalidArgument, "password must be at least %d characters", minAdminPasswordLen)
	}
	// Teams mode: the team screen's rules, as for every other write of this screen (accounts_team.go):
	// an owner's or an entered operator's; the team's creator — and every owner while the team has no
	// live creator — only by themself or an operator; a person whose membership is no longer active
	// is not reset (their password is theirs, in every other team). Re-checked under the team lock in
	// the write's transaction.
	var tp peopleCtx
	if s.teamsOn() {
		var err error
		if tp, _, err = s.teamAccount(ctx, username); err != nil {
			return nil, err
		}
	}
	current, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	az, _ := authsrv.GetAdminAuthz(ctx)
	if current.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, superAccountManageRefusal)
	}
	pwHash, err := s.pwhash.HashPassword(req.NewPassword)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to hash password", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to reset password")
	}
	// Teams mode, team #1: the control plane's transaction (the guard, hash, credential generation,
	// session revoke), then the mirror — the same write as a password change, so old sessions, the
	// platform password and old legacy tokens all die.
	if creds := s.teamOneCredentials(ctx); creds != nil {
		g := platformstore.AccountGuard{TeamID: tp.w.Team.ID, Handle: username, Actor: tp.actor()}
		if err := creds.ResetTeamOnePassword(ctx, g, pwHash); err != nil {
			if _, ok := status.FromError(err); ok {
				return nil, err
			}
			return nil, peopleErr(ctx, "reset password", err)
		}
		s.invalidateAccountAuth(username)
		return &pb_admin.ResetAccountPasswordResponse{}, nil
	}
	refusal, err := s.guardAccount(ctx, tp, username, true, func() error {
		if _, err := s.guardedTarget(ctx, username, az); err != nil {
			return err
		}
		return s.repo.Admin().ChangePassword(ctx, username, pwHash)
	})
	if refusal != nil {
		return nil, refusal
	}
	if isStatus(err) {
		return nil, err
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to reset password",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	s.invalidateAccountAuth(username)
	return &pb_admin.ResetAccountPasswordResponse{}, nil
}

// DeleteAccount removes an admin account.
func (s *Server) DeleteAccount(ctx context.Context, req *pb_admin.DeleteAccountRequest) (*pb_admin.DeleteAccountResponse, error) {
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	// Teams mode: the team screen's rules; a member is removed from the team first (membership and
	// sessions in one transaction, never the last working owner), then the admins row goes.
	var tp peopleCtx
	var member *platformstore.ConsoleMember
	if s.teamsOn() {
		var err error
		if tp, member, err = s.teamAccount(ctx, username); err != nil {
			return nil, err
		}
	}
	current, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	az, _ := authsrv.GetAdminAuthz(ctx)
	if current.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, superAccountManageRefusal)
	}
	// Deleting your own account mid-session is almost always a mistake and can lock
	// you out; require it to be done from another account.
	if caller := authsrv.GetAdminUsername(ctx); caller != "" && caller == username {
		return nil, status.Error(codes.FailedPrecondition, "cannot delete your own account")
	}
	if member != nil {
		if err := s.removeMember(ctx, tp, *member); err != nil {
			return nil, err
		}
	}
	refusal, err := s.guardAccount(ctx, tp, username, false, func() error {
		fresh, err := s.guardedTarget(ctx, username, az)
		if err != nil {
			return err
		}
		if member == nil && fresh.IsSuper {
			if err := s.keepWorkingSuper(ctx, tp, username); err != nil {
				return err
			}
		}
		return s.repo.Admin().DeleteAdmin(ctx, username)
	})
	if refusal != nil {
		return nil, refusal
	}
	if isStatus(err) {
		return nil, err
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to delete account",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to delete account")
	}
	s.invalidateAccountAuth(username)
	return &pb_admin.DeleteAccountResponse{}, nil
}

// accountsWriteAccess reports whether the caller may manage OTHER people's accounts. Fails closed on
// a context that never passed the RBAC interceptor — a handler-side requirement that defaulted to
// «allowed» would be worse than none, because it would look enforced. Mirrors productionWriteAccess.
func accountsWriteAccess(ctx context.Context) bool {
	az, ok := authsrv.GetAdminAuthz(ctx)
	if !ok {
		return false
	}
	if az.FullAccess() {
		return true
	}
	lvl, ok := az.Perms[rbac.SectionAccounts]
	return ok && lvl.Covers(entity.AccessWrite)
}

// SetAccountSpecialties replaces what an account says it does.
//
// СВОЮ СПЕЦИАЛЬНОСТЬ ЧЕЛОВЕК ПРАВИТ САМ, ЧУЖУЮ — ТОЛЬКО С accounts:write. Именно поэтому метод
// стоит в allowlist карты прав, а проверка живёт здесь: держи мы его в wr(SectionAccounts),
// интерсептор отрезал бы правку СВОЕГО аккаунта до входа в хендлер, и разрешать было бы уже негде.
//
// Довод за само разрешение: специальность не несёт ни грамма прав — это самоописание, которым ищут
// человека в пикере владельцев и в упоминаниях. Поле, которое нельзя заполнить без администратора
// аккаунтов, остаётся пустым, а пустой словарь обесценивает и пикер, и поиск людей. Цена ошибки —
// неверная подпись у себя, и её правит чужая рука с accounts:write.
func (s *Server) SetAccountSpecialties(ctx context.Context, req *pb_admin.SetAccountSpecialtiesRequest) (*pb_admin.SetAccountSpecialtiesResponse, error) {
	username := normalizeUsername(req.Username)
	if username == "" {
		return nil, status.Error(codes.InvalidArgument, "username is required")
	}
	caller := normalizeUsername(authsrv.GetAdminUsername(ctx))
	// Пустое имя вызывающего (путь мимо интерсептора) НЕ считается совпадением: иначе
	// неаутентифицированный контекст правил бы аккаунт с пустым именем и попадал в ветку «своё».
	if caller == "" || caller != username {
		if !accountsWriteAccess(ctx) {
			return nil, status.Error(codes.PermissionDenied,
				"accounts:write is required to edit somebody else's specialties")
		}
	}
	specialtyIDs, newSpecialties, err := dto.ConvertPbSpecialtySelectionToEntity(req.SpecialtyIds, req.NewSpecialties)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	account, err := s.repo.Admin().GetAdminByUsername(ctx, username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	if err := s.repo.Admin().SetSpecialties(ctx, account.Id, specialtyIDs, newSpecialties); err != nil {
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "specialty_id does not reference an existing specialty")
		}
		if errors.Is(err, entity.ErrAdminSpecialtyVocabularyFull) {
			// FailedPrecondition, а не InvalidArgument: запрос корректен, переполнен мир.
			return nil, status.Errorf(codes.FailedPrecondition,
				"the shared specialty vocabulary is full (%d); pick an existing one instead of adding a new name",
				entity.MaxAdminSpecialtyVocabulary)
		}
		slog.Default().ErrorContext(ctx, "failed to set account specialties",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to set specialties")
	}
	// Перечитываем: имя, набранное в другом регистре, схлопывается на существующую
	// запись словаря, и чипы обязаны показать то, что ЛЕЖИТ, а не то, что отправили.
	stored, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil {
		slog.Default().ErrorContext(ctx, "specialties saved but could not be read back",
			slog.String("username", username), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "specialties were saved but could not be read back")
	}
	return &pb_admin.SetAccountSpecialtiesResponse{Specialties: stored.Specialties}, nil
}

// DeleteAccountSpecialty removes one entry from the SHARED specialty vocabulary, refused while
// accounts still carry it.
//
// ПРАВО ЗДЕСЬ СТРОЖЕ, ЧЕМ У ЗАПИСИ, И ПРОВЕРЯЕТ ЕГО ИНТЕРСЕПТОР, А НЕ ХЕНДЛЕР. SetAccountSpecialties
// выше стоит в allowlist, потому что человек правит своё самоописание, и никакой проверки до входа
// в хендлер быть не может. Здесь ровно наоборот: своего аккаунта действие не касается вовсе — оно
// снимает слово у всех, кто мог бы его выбрать, — поэтому метод классифицирован wr(SectionAccounts)
// в карте прав, и без accounts:write сюда не доходят. Никакой ручной проверки прав в теле нет
// намеренно: вторая проверка рядом с интерсепторной расходится с ней при первой же правке карты.
func (s *Server) DeleteAccountSpecialty(ctx context.Context, req *pb_admin.DeleteAccountSpecialtyRequest) (*pb_admin.DeleteAccountSpecialtyResponse, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "specialty name is required")
	}
	if err := s.repo.Admin().DeleteSpecialty(ctx, name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "specialty %q not found", name)
		}
		if errors.Is(err, entity.ErrAdminSpecialtyInUse) {
			// %v, а не своя формулировка: число держателей уже вшито в текст ошибки
			// (entity.NewErrAdminSpecialtyInUse), и оно — единственное, что делает отказ
			// действием, а не тупиком: человек знает, что сначала надо переназначить N
			// аккаунтов. Та же форма ответа, что у DeleteFileTopic.
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		// Аккаунт, поставивший себе эту специальность между проверкой и DELETE, приходит сюда
		// сырым нарушением внешнего ключа. Ситуация та же — и ответ тот же, а не 500.
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Errorf(codes.FailedPrecondition, "specialty %q is still carried by accounts", name)
		}
		slog.Default().ErrorContext(ctx, "failed to delete account specialty",
			slog.String("specialty", name), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "failed to delete specialty")
	}
	return &pb_admin.DeleteAccountSpecialtyResponse{}, nil
}

// ensureNotLastSuper returns FailedPrecondition when only one enabled super-admin
// remains, so the caller does not remove or demote the last one.
func (s *Server) ensureNotLastSuper(ctx context.Context) error {
	n, err := s.repo.Admin().CountSuperAdmins(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "failed to count super admins", slog.String("err", err.Error()))
		return status.Error(codes.Internal, "failed to verify super-admin count")
	}
	if n <= 1 {
		return errLastSuper
	}
	return nil
}

var errLastSuper = status.Error(codes.FailedPrecondition, "cannot remove the last super-admin")

// keepWorkingSuper refuses taking the super row username out of work when no other would be left.
// Called inside guardAccount's write, right before the admins row write: in teams mode that is
// under the team lock every people change takes, and the other working owner (an active owner
// whose admins row is super and enabled) is read there, fresh — two owners disabling each other,
// or a disable racing a removal, cannot both pass on a stale count (Codex on #183, finding 3).
func (s *Server) keepWorkingSuper(ctx context.Context, p peopleCtx, username string) error {
	if !s.teamsOn() {
		return s.ensureNotLastSuper(ctx)
	}
	others, err := s.mirrorOwners(ctx, p, username)
	if err != nil {
		return err
	}
	if len(others) == 0 {
		return errLastSuper
	}
	return nil
}

// guardedTarget re-reads the target account inside a guarded write (under the team lock in teams
// mode) and refuses a super target to a caller without full access: the role and super flag that
// decide the write are the ones standing now, not the ones read before the guard.
func (s *Server) guardedTarget(ctx context.Context, username string, az authsrv.AdminAuthz) (*entity.AdminAccount, error) {
	acc, err := s.repo.Admin().GetAccountWithPermissions(ctx, username)
	if err != nil || acc == nil {
		return nil, status.Errorf(codes.NotFound, "account %q not found", username)
	}
	if acc.IsSuper && !az.FullAccess() {
		return nil, status.Error(codes.PermissionDenied, superAccountManageRefusal)
	}
	return acc, nil
}

// isStatus: err is already the caller's answer (a refusal from inside a guarded write).
func isStatus(err error) bool {
	_, ok := status.FromError(err)
	return err != nil && ok
}

func normalizeUsername(u string) string { return strings.ToLower(strings.TrimSpace(u)) }

// toEntityPermissions validates and converts request permissions. When super is
// true, per-section grants are irrelevant and dropped. Duplicate or unknown
// sections and unspecified access levels are rejected.
func toEntityPermissions(super bool, in []*pb_admin.AdminPermission) ([]entity.AdminPermission, error) {
	if super {
		return nil, nil
	}
	out := make([]entity.AdminPermission, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		if !rbac.ValidSection(p.Section) {
			return nil, status.Errorf(codes.InvalidArgument, "unknown section %q", p.Section)
		}
		access, err := toEntityAccess(p.Access)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[p.Section]; dup {
			return nil, status.Errorf(codes.InvalidArgument, "duplicate section %q", p.Section)
		}
		seen[p.Section] = struct{}{}
		out = append(out, entity.AdminPermission{Section: p.Section, Access: access})
	}
	return out, nil
}

func toEntityAccess(a pb_admin.AccessLevel) (entity.AccessLevel, error) {
	switch a {
	case pb_admin.AccessLevel_ACCESS_LEVEL_READ:
		return entity.AccessRead, nil
	case pb_admin.AccessLevel_ACCESS_LEVEL_WRITE:
		return entity.AccessWrite, nil
	default:
		return "", status.Error(codes.InvalidArgument, "access level must be READ or WRITE")
	}
}

func toProtoAccess(a entity.AccessLevel) pb_admin.AccessLevel {
	switch a {
	case entity.AccessRead:
		return pb_admin.AccessLevel_ACCESS_LEVEL_READ
	case entity.AccessWrite:
		return pb_admin.AccessLevel_ACCESS_LEVEL_WRITE
	default:
		return pb_admin.AccessLevel_ACCESS_LEVEL_UNSPECIFIED
	}
}

func toProtoAccount(a *entity.AdminAccount) *pb_admin.AdminAccount {
	effective := a.EffectivePermissions()
	perms := make([]*pb_admin.AdminPermission, 0, len(effective))
	for _, p := range effective {
		perms = append(perms, &pb_admin.AdminPermission{Section: p.Section, Access: toProtoAccess(p.Access)})
	}
	acc := &pb_admin.AdminAccount{
		Username:    a.Username,
		IsSuper:     a.IsSuper,
		Disabled:    a.Disabled,
		Permissions: perms,
		Specialties: a.Specialties,
	}
	if !a.CreatedAt.IsZero() {
		acc.CreatedAt = timestamppb.New(a.CreatedAt)
	}
	if !a.UpdatedAt.IsZero() {
		acc.UpdatedAt = timestamppb.New(a.UpdatedAt)
	}
	return acc
}

// permsToProto converts a resolved section→access map (sorted by section for a
// stable response) to proto permissions.
func permsToProto(perms map[string]entity.AccessLevel) []*pb_admin.AdminPermission {
	out := make([]*pb_admin.AdminPermission, 0, len(perms))
	for section, access := range perms {
		out = append(out, &pb_admin.AdminPermission{Section: section, Access: toProtoAccess(access)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Section < out[j].Section })
	return out
}
