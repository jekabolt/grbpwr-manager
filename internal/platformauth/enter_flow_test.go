package platformauth

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/jwtauth/v5"
	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const entryIP = "192.0.2.10"

func entryBearer(t *testing.T, s *Service, claims jwt.TeamClaims, ttl time.Duration) string {
	t.Helper()
	token, err := jwt.NewTeamTokenAt(s.d.JWT, ttl, claims, s.now())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func entryClaims(t *testing.T, s *Service, token string) jwt.TeamClaims {
	t.Helper()
	c, err := jwt.VerifyTeamToken(s.d.JWT, token, &jwt.Expectations{Audience: jwt.AudTeam})
	if err != nil || c.Legacy || c.Operator || c.Audience != jwt.AudTeam {
		t.Fatalf("expected ordinary workspace bearer: %v", err)
	}
	return c
}

func TestEnterWorkspaceInput(t *testing.T) {
	// No store: none of these requests may get to a lookup.
	s := &Service{d: Deps{JWT: jwtauth.New("HS256", []byte(testPepper), nil), Now: time.Now}}
	ctx := ctxFrom(entryIP, "prof-alpha")
	legacy, err := jwt.NewAdminToken(s.d.JWT, time.Hour, "anna", true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := jwt.TeamClaims{UserID: 301, Handle: "anna", SessionID: "session", Audience: jwt.AudRoot}
	root := entryBearer(t, s, c, time.Hour)
	s.d.Now = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	expired := entryBearer(t, s, c, time.Minute)
	s.d.Now = time.Now
	c.Audience = jwt.AudConsole
	console := entryBearer(t, s, c, time.Hour)
	c.Audience, c.TeamID = jwt.AudTeam, 30
	team := entryBearer(t, s, c, time.Hour)
	c.Operator = true
	for name, token := range map[string]string{
		"missing": "", "invalid": "bad", "expired": expired, "legacy": legacy, "console": console,
		"team": team, "operator": entryBearer(t, s, c, time.Hour),
	} {
		_, err := s.EnterWorkspace(ctx, token, &auth.EnterWorkspaceRequest{TeamSlug: "prof-alpha"})
		wantKey(t, err, codes.Unauthenticated, "sign_in_again", name)
	}
	for _, slug := range []string{"", " ", "xx", "-abc", "abc-", "ab--cd", "a.b", "a/b", "a_bc", "ébc", strings.Repeat("a", 41)} {
		_, err := s.EnterWorkspace(ctx, root, &auth.EnterWorkspaceRequest{TeamSlug: slug})
		wantKey(t, err, codes.InvalidArgument, "bad_team", slug)
	}
}

func TestEnterWorkspaceMint(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := now
	g := platformstore.WorkspaceGrant{
		User: platformstore.User{ID: 301, Handle: "anna"},
		Team: tenant.Team{ID: 30, Slug: "alpha", DBName: "alpha", Status: tenant.StatusActive},
		Role: "member", SID: "child",
		Head: platformstore.SessionHead{Aud: platformstore.SessionRoot, CreatedAt: now},
	}
	perms := []entity.AdminPermission{{Section: rbac.SectionOrders, Access: entity.AccessRead}}
	var wait time.Duration
	s := &Service{d: Deps{
		JWT: jwtauth.New("HS256", []byte(testPepper), nil), TeamTTL: time.Hour,
		Now: func() time.Time { return clock },
		Hooks: Hooks{TeamAccount: func(_ context.Context, team tenant.Team, handle string) (TeamAccount, bool, error) {
			if team.ID != g.Team.ID || handle != g.User.Handle {
				t.Fatal("looked up the wrong account")
			}
			clock = clock.Add(wait)
			return TeamAccount{Perms: perms}, true, nil
		}},
	}}
	for _, tc := range []struct{ signed, remaining, want time.Duration }{
		{RootSessionTTL, RootSessionTTL, time.Hour},
		{time.Minute, RootSessionTTL, time.Minute},
		{time.Hour, 90*time.Second + 345*time.Millisecond, 90 * time.Second},
	} {
		g.Head.CreatedAt = now.Add(tc.remaining - RootSessionTTL)
		token, enabled, err := s.mintEntry(t.Context(), g, now, now.Add(tc.signed))
		if err != nil || enabled {
			t.Fatalf("mint: %v", err)
		}
		c := entryClaims(t, s, token)
		if c.SessionID != g.SID || c.TeamID != g.Team.ID || c.UserID != g.User.ID || c.Handle != g.User.Handle ||
			c.Super || !slices.Equal(c.Perms, rbac.EncodePermissions(perms)) || !c.Expires.Equal(now.Add(tc.want)) {
			t.Fatalf("wrong child claims for %v", tc)
		}
	}
	wait = time.Minute
	if token, _, err := s.mintEntry(t.Context(), g, now, now.Add(wait)); token != "" || !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("expiry during workspace read: %v", err)
	}
}

func entryExec(t *testing.T, f *flow, q string, args ...any) {
	t.Helper()
	if _, err := f.st.DB().Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func newEntryFlow(t *testing.T) (*flow, string) {
	t.Helper()
	f := newFlow(t)
	seedProfiles(t, f)
	entryExec(t, f, "UPDATE user_session SET created_at = ?, cred_gen = 0", f.clock)
	f.teams.ensured["prof-anna"] = []entity.AdminPermission{{Section: rbac.SectionProducts, Access: entity.AccessWrite}}
	f.teams.ensured["prof-boris"] = nil
	// Deliberately give the root different rights from the member.
	root := entryBearer(t, f.svc, jwt.TeamClaims{UserID: 301, Handle: "prof-anna", SessionID: profAnnaRootSID,
		Audience: jwt.AudRoot, Super: true, Perms: []string{"orders:write"}}, RootSessionTTL)
	return f, root
}

func enterAt(f *flow, root, ip, slug string) (*auth.EnterWorkspaceResponse, error) {
	return f.svc.EnterWorkspace(ctxFrom(ip, ""), root, &auth.EnterWorkspaceRequest{TeamSlug: slug})
}

func TestEnterWorkspaceRoot(t *testing.T) {
	f, root := newEntryFlow(t)
	const limitedSID = "limited0000000000000000000000000"
	entryExec(t, f, "INSERT INTO user_session (sid,user_id,aud,cred_gen,parent_sid,created_at) VALUES (?,301,'root',0,?,?)", limitedSID, profAnnaTeamSID, f.clock)
	limited := profToken(t, f, 301, "prof-anna", limitedSID, 0, false)
	_, err := enterAt(f, limited, entryIP, "prof-alpha")
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "limited workspace entry")
	_, err = f.svc.ListMyTeams(t.Context(), limited, &auth.ListMyTeamsRequest{})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "limited list")
	_, err = f.svc.CreateTeam(t.Context(), limited, &auth.CreateTeamRequest{})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "limited creation")
	_, err = f.svc.UpdateMyProfile(t.Context(), limited, &auth.UpdateMyProfileRequest{})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "limited profile")
	_, err = f.svc.AcceptMyInvite(t.Context(), limited, &auth.AcceptMyInviteRequest{})
	wantKey(t, err, codes.FailedPrecondition, "full_sign_in", "limited invite")
	foreign := entryBearer(t, f.svc, jwt.TeamClaims{UserID: 301, Handle: "prof-boris", SessionID: profAnnaRootSID, Audience: jwt.AudRoot}, RootSessionTTL)
	_, err = enterAt(f, foreign, entryIP, "prof-alpha")
	wantKey(t, err, codes.Unauthenticated, "sign_in_again", "wrong handle")
	for _, tc := range []struct{ name, change string }{
		{"stale", "cred_gen = 1"}, {"unknown generation", "cred_gen = NULL"},
		{"revoked", "revoked_at = UTC_TIMESTAMP(3)"}, {"wrong audience", "aud = 'console'"},
		{"another user", "user_id = 302"}, {"team-bound", "team_id = 30"},
	} {
		entryExec(t, f, "UPDATE user_session SET "+tc.change+" WHERE sid = ?", profAnnaRootSID)
		_, err := enterAt(f, root, entryIP, "prof-alpha")
		wantKey(t, err, codes.Unauthenticated, "sign_in_again", tc.name)
		entryExec(t, f, "UPDATE user_session SET cred_gen = 0, revoked_at = NULL, aud = 'root', user_id = 301, team_id = NULL WHERE sid = ?", profAnnaRootSID)
	}
	entryExec(t, f, "UPDATE platform_user SET status = 'disabled' WHERE id = 301")
	_, err = enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.Unauthenticated, "sign_in_again", "disabled account")
	entryExec(t, f, "UPDATE platform_user SET status = 'active' WHERE id = 301")
	entryExec(t, f, "UPDATE user_session SET created_at = ? WHERE sid = ?", f.clock.Add(-RootSessionTTL), profAnnaRootSID)
	_, err = enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.Unauthenticated, "sign_in_again", "absolute lifetime")
	entryExec(t, f, "DELETE FROM user_session WHERE sid = ?", profAnnaRootSID)
	_, err = enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.Unauthenticated, "sign_in_again", "missing row")
	if f.count("SELECT COUNT(*) FROM auth_attempt") != 0 {
		t.Fatal("a refused bearer spent an entry")
	}
}

func TestEnterWorkspaceAccess(t *testing.T) {
	f, root := newEntryFlow(t)
	before := f.sessionCount()
	refuse := func(slug string, code codes.Code, key string) {
		t.Helper()
		got, err := enterAt(f, root, entryIP, slug)
		wantKey(t, err, code, key, slug)
		if got != nil || !bytes.Equal(statusBytes(t, err), statusBytes(t, status.Error(code, key))) {
			t.Fatalf("%s: extra refusal fields", slug)
		}
	}
	denied := func(slug string) { t.Helper(); refuse(slug, codes.PermissionDenied, "no_access") }
	denied("unknown")
	for _, state := range []string{"active", "review", "provisioning", "suspended", "deleted"} {
		entryExec(t, f, "UPDATE team SET status = ? WHERE id = 31", state)
		denied("prof-beta")
	}
	if _, err := f.st.Directory().BySlug(t.Context(), "prof-alpha"); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"deleted", "pending"} {
		entryExec(t, f, "UPDATE team SET status = ? WHERE id = 30", state)
		denied("prof-alpha")
	}
	entryExec(t, f, "UPDATE team SET status = 'review' WHERE id = 30")
	refuse("prof-alpha", codes.FailedPrecondition, "team_awaiting_approval")
	entryExec(t, f, "UPDATE team SET status = 'provisioning' WHERE id = 30")
	refuse("prof-alpha", codes.Unavailable, "preparing")
	entryExec(t, f, "UPDATE team SET status = 'active' WHERE id = 30")
	f.behind[30] = true
	refuse("prof-alpha", codes.Unavailable, "updating")
	entryExec(t, f, "UPDATE team_member SET status = 'removed' WHERE team_id = 30 AND user_id = 301")
	denied("prof-alpha")
	entryExec(t, f, "UPDATE team_member SET status = 'active' WHERE team_id = 30 AND user_id = 301")
	f.behind[30] = false
	f.teams.adminDisable("prof-anna")
	denied("prof-alpha")
	delete(f.teams.ensured, "prof-anna")
	denied("prof-alpha")
	f.teams.ensured["prof-anna"], f.teams.disabled["prof-anna"] = nil, false
	refuse("prof-alpha", codes.Unavailable, "updating") // role mirror disagrees
	f.svc.d.Hooks.TeamAccount = func(context.Context, tenant.Team, string) (TeamAccount, bool, error) {
		return TeamAccount{}, false, errors.New("private workspace error")
	}
	refuse("prof-alpha", codes.Internal, "try_again")
	entryExec(t, f, "UPDATE team SET db_name = NULL WHERE id = 30")
	denied("prof-alpha")
	if f.sessionCount() != before || f.count("SELECT COUNT(*) FROM auth_attempt") != 0 {
		t.Fatal("a refusal created a session or spent a reservation")
	}
}

func TestEnterWorkspaceCanonical(t *testing.T) {
	f, root := newEntryFlow(t)
	if err := f.st.RenameTeam(t.Context(), 30, "new-alpha", "New Alpha", f.clock); err != nil {
		t.Fatal(err)
	}
	r, err := f.svc.EnterWorkspace(ctxFrom(entryIP, "prof-beta"), root, &auth.EnterWorkspaceRequest{TeamSlug: " PROF-ALPHA "})
	if err != nil {
		t.Fatal(err)
	}
	m := r.GetTeam()
	c := entryClaims(t, f.svc, r.GetToken())
	if m.GetSlug() != "new-alpha" || m.GetName() != "New Alpha" || m.GetRole() != "member" || m.GetReadOnly() || !m.GetReady() ||
		c.UserID != 301 || c.TeamID != 30 || c.Handle != "prof-anna" || c.Super || !slices.Equal(c.Perms, rbac.EncodePermissions(f.teams.ensured["prof-anna"])) ||
		f.sessionParent(c.SessionID) != profAnnaRootSID || !c.Expires.Equal(f.clock.Add(time.Hour)) {
		t.Fatal("wrong workspace, membership, claims, parent or expiry")
	}
	if f.count("SELECT COUNT(*) FROM email_token") != 0 || f.count("SELECT COUNT(*) FROM user_session WHERE sid = ? AND cred_gen = 0 AND ip = ?", c.SessionID, entryIP) != 1 {
		t.Fatal("unexpected code or missing session metadata")
	}
	if f.count("SELECT COUNT(*) FROM platform_audit WHERE action = 'signin' AND actor_user_id = 301 AND team_id = 30 AND JSON_LENGTH(detail) = 1 AND detail->>'$.target' = 'workspace'") != 1 {
		t.Fatal("expected one scoped sign-in audit")
	}
	entryExec(t, f, "UPDATE team_slug_history SET redirect_until = UTC_TIMESTAMP(3)")
	_, err = enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.PermissionDenied, "no_access", "expired redirect")
	entryExec(t, f, "UPDATE team SET status = 'suspended' WHERE id = 30")
	entryExec(t, f, "UPDATE team_member SET role = 'owner' WHERE team_id = 30 AND user_id = 301")
	f.teams.ensured["prof-anna"] = nil
	r, err = enterAt(f, root, entryIP, "new-alpha")
	if err != nil || !r.GetTeam().GetReadOnly() || !r.GetTeam().GetReady() || r.GetTeam().GetRole() != "owner" || !entryClaims(t, f.svc, r.GetToken()).Super {
		t.Fatalf("suspended owner: %v", err)
	}
}

func TestEnterWorkspaceRefresh(t *testing.T) {
	f, root := newEntryFlow(t)
	ctx := ctxFrom(entryIP, "prof-alpha")
	// The root JWT itself can have less time left than the database ceiling.
	short := entryBearer(t, f.svc, jwt.TeamClaims{UserID: 301, Handle: "prof-anna", SessionID: profAnnaRootSID, Audience: jwt.AudRoot}, 5*time.Minute)
	r, err := enterAt(f, short, entryIP, "prof-alpha")
	if err != nil || !f.tokenExp(r.GetToken()).Equal(f.tokenExp(short)) {
		t.Fatalf("short bearer expiry: %v", err)
	}
	f.clock = f.clock.Add(-time.Minute)
	end := f.clock.Add(10 * time.Minute)
	entryExec(t, f, "UPDATE user_session SET created_at = ? WHERE sid = ?", end.Add(-RootSessionTTL+345*time.Millisecond), profAnnaRootSID)
	r, err = enterAt(f, root, entryIP, "prof-alpha")
	if err != nil || !f.tokenExp(r.GetToken()).Equal(end) {
		t.Fatalf("absolute expiry: %v", err)
	}
	old := entryClaims(t, f.svc, r.GetToken())
	f.clock = f.clock.Add(time.Minute)
	next := []entity.AdminPermission{{Section: rbac.SectionOrders, Access: entity.AccessRead}}
	f.teams.ensured["prof-anna"] = next
	if _, err := f.st.RevokeRightsSessions(ctx, 301, 30, f.clock); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.RefreshTeamSession(ctx, r.GetToken(), 31)
	wantCode(t, err, codes.Unauthenticated, "wrong team")
	swap, err := f.svc.RefreshTeamSession(ctx, r.GetToken(), 30)
	if err != nil {
		t.Fatal(err)
	}
	c := entryClaims(t, f.svc, swap.GetToken())
	if c.SessionID == old.SessionID || f.sessionParent(c.SessionID) != profAnnaRootSID || !c.Expires.Equal(end) ||
		c.Super || !slices.Equal(c.Perms, rbac.EncodePermissions(next)) {
		t.Fatal("refresh changed device or expiry, or missed the new rights")
	}
	_, err = f.svc.RefreshTeamSession(ctx, r.GetToken(), 30)
	wantCode(t, err, codes.Unauthenticated, "spent")
	if err := f.st.MarkRightsRevoked(ctx, c.SessionID, f.clock); err != nil {
		t.Fatal(err)
	}
	// Leave the mark in place so the independent check of the head must refuse.
	if err := f.st.RevokeSession(ctx, profAnnaRootSID, f.clock); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.RefreshTeamSession(ctx, swap.GetToken(), 30)
	wantCode(t, err, codes.Unauthenticated, "revoked head")
}

func TestEnterWorkspaceBudget(t *testing.T) {
	f, root := newEntryFlow(t)
	const otherIP = "192.0.2.11"
	borisSID := strings.Repeat("b", 32)
	if err := f.st.CreateSession(t.Context(), borisSID, 302, 0, platformstore.SessionRoot, 0, f.clock); err != nil {
		t.Fatal(err)
	}
	boris := entryBearer(t, f.svc, jwt.TeamClaims{UserID: 302, Handle: "prof-boris", SessionID: borisSID, Audience: jwt.AudRoot}, RootSessionTTL)
	// Same source, same account. Neither kind of refusal reserves a slot.
	for range 3 {
		_, err := enterAt(f, root, entryIP, "prof-beta")
		wantKey(t, err, codes.PermissionDenied, "no_access", "not a member")
	}
	f.teams.adminDisable("prof-anna")
	_, err := enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.PermissionDenied, "no_access", "disabled")
	f.teams.disabled["prof-anna"] = false

	parallel := func(n, successes int) {
		t.Helper()
		start := make(chan struct{})
		type result struct {
			resp *auth.EnterWorkspaceResponse
			err  error
		}
		results := make(chan result, n)
		for range n {
			go func() {
				<-start
				r, err := enterAt(f, root, entryIP, "prof-alpha")
				results <- result{r, err}
			}()
		}
		close(start)
		seen := map[string]bool{}
		for range n {
			r := <-results
			if r.err != nil {
				wantKey(t, r.err, codes.ResourceExhausted, "too_many_attempts", "parallel")
				continue
			}
			seen[entryClaims(t, f.svc, r.resp.GetToken()).SessionID] = true
		}
		if len(seen) != successes {
			t.Fatalf("distinct successful mints = %d, want %d", len(seen), successes)
		}
	}
	parallel(5, 5)
	for i := 6; i <= 59; i++ {
		if _, err := enterAt(f, root, entryIP, "prof-alpha"); err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
	}
	parallel(5, 1)
	f.teams.adminDisable("prof-anna")
	for _, slug := range []string{"unknown", "prof-beta", "prof-alpha"} {
		_, err := enterAt(f, root, entryIP, slug)
		wantKey(t, err, codes.ResourceExhausted, "too_many_attempts", "exhausted budget "+slug)
	}
	f.teams.disabled["prof-anna"] = false
	_, err = enterAt(f, root, otherIP, "prof-alpha")
	wantKey(t, err, codes.ResourceExhausted, "too_many_attempts", "same user, new IP")
	if f.count("SELECT COUNT(*) FROM auth_attempt") != 2 || f.count("SELECT COUNT(*) FROM auth_attempt WHERE attempt_count = 60") != 2 ||
		f.count("SELECT COUNT(*) FROM user_session WHERE parent_sid = ?", profAnnaRootSID) != 60 {
		t.Fatal("a refusal charged the other bucket or left a session")
	}
	if _, err = enterAt(f, boris, entryIP, "prof-alpha"); err != nil {
		t.Fatalf("first account exhausted the shared office budget: %v", err)
	}
	// Fill the shared bucket to the last available entry.
	entryExec(t, f, "UPDATE auth_attempt SET attempt_count = 599 WHERE attempt_key = ?", AuthAttemptKey("enter:ip", "", entryIP))
	if _, err = enterAt(f, boris, entryIP, "prof-alpha"); err != nil {
		t.Fatalf("600th entry: %v", err)
	}
	_, err = enterAt(f, boris, entryIP, "prof-alpha")
	wantKey(t, err, codes.ResourceExhausted, "too_many_attempts", "shared IP exhausted")
	if _, err := enterAt(f, boris, otherIP, "prof-alpha"); err != nil {
		t.Fatalf("independent budgets: %v", err)
	}
	f.clock = f.clock.Add(time.Hour)
	if _, err := enterAt(f, root, entryIP, "prof-alpha"); err != nil {
		t.Fatalf("next hour: %v", err)
	}
}

func TestEnterWorkspaceChain(t *testing.T) {
	for _, ending := range []string{"device", "everywhere", "reset", "password", "remove", "delete"} {
		t.Run(ending, func(t *testing.T) {
			f, root := newEntryFlow(t)
			ctx := ctxFrom(entryIP, "prof-alpha")
			r, err := enterAt(f, root, entryIP, "prof-alpha")
			if err != nil {
				t.Fatal(err)
			}
			child := entryClaims(t, f.svc, r.GetToken())
			if _, err := f.svc.GetMyProfile(ctx, r.GetToken(), &auth.GetMyProfileRequest{}); err != nil {
				t.Fatalf("new session: %v", err)
			}
			// A tab that already lost its rights still has a one-use refresh.
			// The same ending must kill that permission and the live tab.
			marked, err := enterAt(f, root, entryIP, "prof-alpha")
			if err != nil {
				t.Fatal(err)
			}
			old := entryClaims(t, f.svc, marked.GetToken())
			if err := f.st.MarkRightsRevoked(ctx, old.SessionID, f.clock); err != nil {
				t.Fatal(err)
			}
			if f.count("SELECT COUNT(*) FROM user_session WHERE sid = ? AND rights_revoked_at IS NOT NULL", old.SessionID) != 1 {
				t.Fatal("missing initial rights mark")
			}
			switch ending {
			case "device":
				_, err = f.svc.SignOut(ctx, root, true)
			case "everywhere":
				_, err = f.st.SignOutAccount(ctx, platformstore.AccountSignOut{UserID: 301, SID: profAnnaRootSID, Audience: platformstore.SessionRoot}, f.clock)
			case "reset":
				entryExec(t, f, "INSERT INTO email_token (user_id, purpose, token_hash, expires_at) VALUES (301, 'reset', ?, ?)", HashToken("reset"), f.clock.Add(time.Hour))
				_, err = f.svc.ResetPassword(ctx, &auth.ResetPasswordRequest{Token: "reset", NewPassword: "fresh-password"})
			case "password":
				other := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
				_, err = f.svc.ChangeMyPassword(ctx, other, &auth.ChangeMyPasswordRequest{CurrentPassword: profPassword, NewPassword: "fresh-password", SignOutOthers: true})
			case "remove":
				_, err = f.st.RemoveMember(ctx, platformstore.MemberChangeParams{TeamID: 30, UserID: 301, Actor: platformstore.Actor{UserID: 302}, Now: f.clock})
			case "delete":
				_, err = f.st.DeleteTeam(ctx, 30, f.clock, platformstore.DeleteRetention)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := f.st.TeamSession(ctx, child.SessionID, 301, 30); err != nil || ok {
				t.Fatalf("ended child still usable: %v", err)
			}
			if f.count("SELECT COUNT(*) FROM user_session WHERE parent_sid = ? AND rights_revoked_at IS NOT NULL", profAnnaRootSID) != 0 {
				t.Fatal("ending left a rights mark")
			}
			for _, tab := range []*auth.EnterWorkspaceResponse{r, marked} {
				_, err = f.svc.RefreshTeamSession(ctx, tab.GetToken(), 30)
				wantCode(t, err, codes.Unauthenticated, "no refresh after "+ending)
			}
		})
	}
}

func TestEnterWorkspaceJoinRecovery(t *testing.T) {
	// Only the pending marker of a committed join permits the hand-off's repair.
	team := tenant.Team{ID: 30, Slug: "prof-alpha", DBName: "alpha", Status: tenant.StatusActive}
	row := TeamAccount{Disabled: true}
	enables := 0
	s := &Service{d: Deps{Hooks: Hooks{
		TeamAccount: func(context.Context, tenant.Team, string) (TeamAccount, bool, error) {
			return row, true, nil
		},
		EnableMember: func(context.Context, tenant.Team, string) (bool, error) {
			enables++
			if !row.JoinPending {
				return false, nil
			}
			row = TeamAccount{Perms: []entity.AdminPermission{{Section: rbac.SectionOrders, Access: entity.AccessRead}}}
			return true, nil
		},
	}}}
	read := func() (TeamAccount, bool, error) { return s.entryRights(t.Context(), team, "anna", "member") }
	if _, enabled, err := read(); !errors.Is(err, platformstore.ErrNotMember) || enabled || enables != 0 {
		t.Fatalf("admin disable overridden: %v", err)
	}
	row.JoinPending = true
	if acc, enabled, err := read(); err != nil || !enabled || acc.Disabled || !slices.Equal(acc.Perms, row.Perms) {
		t.Fatalf("did not read the finished join: %v", err)
	}
	if _, enabled, err := read(); err != nil || enabled || enables != 1 {
		t.Fatalf("retried the enable: %v", err)
	}
	row.Super = true
	if _, _, err := read(); status.Code(err) != codes.Unavailable {
		t.Fatalf("stale super mirror: %v", err)
	}
}

func TestEnterWorkspaceRefusedAttempts(t *testing.T) {
	f, root := newEntryFlow(t)
	for range MaxWorkspaceAttemptsPerMin {
		_, err := enterAt(f, root, entryIP, "unknown")
		wantKey(t, err, codes.PermissionDenied, "no_access", "refusal")
	}
	_, err := enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.ResourceExhausted, "too_many_attempts", "session budget")
	if f.count(`SELECT COUNT(*) FROM platform_audit WHERE action = 'workspace_denied' AND team_id IS NULL
 AND JSON_LENGTH(detail) = 1 AND detail->>'$.reason' = 'no_access'`) != MaxWorkspaceAttemptsPerMin {
		t.Fatal("expected generic denial audit")
	}
	sid := strings.Repeat("c", 32)
	if err := f.st.CreateSession(t.Context(), sid, 301, 0, platformstore.SessionRoot, 0, f.clock); err != nil {
		t.Fatal(err)
	}
	other := entryBearer(t, f.svc, jwt.TeamClaims{UserID: 301, Handle: "prof-anna", SessionID: sid, Audience: jwt.AudRoot}, RootSessionTTL)
	if _, err := enterAt(f, other, entryIP, "prof-alpha"); err != nil {
		t.Fatalf("unrelated device: %v", err)
	}
}

func TestEnterWorkspaceRightsDeadline(t *testing.T) {
	f, root := newEntryFlow(t)
	f.svc.d.Hooks.TeamAccount = func(ctx context.Context, _ tenant.Team, _ string) (TeamAccount, bool, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > workspaceRightsTimeout {
			t.Fatal("missing server deadline")
		}
		return TeamAccount{}, false, context.DeadlineExceeded
	}
	before := f.sessionCount()
	_, err := enterAt(f, root, entryIP, "prof-alpha")
	wantKey(t, err, codes.Internal, "try_again", "rights deadline")
	if f.sessionCount() != before || f.count("SELECT COUNT(*) FROM auth_attempt") != 0 {
		t.Fatal("failed lookup charged a session")
	}
}

func TestProviderExchangeRejectsRetiredTransfers(t *testing.T) {
	f, _ := newEntryFlow(t)
	before := f.sessionCount()
	for _, purpose := range []string{"signin", "handoff"} {
		code, hash, err := NewToken()
		if err != nil {
			t.Fatal(err)
		}
		entryExec(t, f, "INSERT INTO email_token(user_id,team_id,purpose,token_hash,code_hash,parent_sid,expires_at) VALUES (301,30,?,?,?,?,?)", purpose, hash, hsChallenge, profAnnaTeamSID, f.clock.Add(time.Hour))
		got, err := f.svc.ExchangeSignInCode(ctxFrom(entryIP, ""), &auth.ExchangeSignInCodeRequest{Code: code, Verifier: hsVerifier})
		wantCode(t, err, codes.InvalidArgument, purpose)
		if got.GetToken() != "" || f.sessionCount() != before {
			t.Fatal("retired transfer yielded a session")
		}
	}
}
