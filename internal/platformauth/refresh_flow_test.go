package platformauth

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// TestRefreshTeamSessionFlow (accounts-flow D1): after a rights change the old token is swapped for
// one with the current rights (sections, admin → not admin and back), once; a live, foreign-team,
// expired or rights-mid-write token is not, and a write that lands after the swap leaves no token
// with the old rights.
func TestRefreshTeamSessionFlow(t *testing.T) {
	f := newFlow(t)
	seedProfiles(t, f)
	if _, err := f.st.DB().Exec(`UPDATE user_session s JOIN platform_user u ON u.id = s.user_id SET s.cred_gen = u.credential_gen`); err != nil {
		t.Fatal(err)
	}
	alpha := ctxFrom("10.9.0.1", "prof-alpha")
	setRights := func(role string, perms []entity.AdminPermission) {
		t.Helper()
		if _, err := f.st.DB().Exec(`UPDATE team_member SET role = ?, entry_pending = 0 WHERE team_id = 30 AND user_id = 301`, role); err != nil {
			t.Fatal(err)
		}
		f.teams.mu.Lock()
		f.teams.ensured["prof-anna"], f.teams.disabled["prof-anna"] = perms, false
		f.teams.mu.Unlock()
	}
	// mark ends sid as a rights change does (platformstore.revokeTeamSessionsTx with rights).
	mark := func(sid string) {
		t.Helper()
		if _, err := f.st.DB().Exec(`UPDATE user_session SET revoked_at = ?, rights_revoked_at = ? WHERE sid = ?`, f.clock, f.clock, sid); err != nil {
			t.Fatal(err)
		}
	}
	claimsOf := func(tok string) jwt.TeamClaims {
		t.Helper()
		c, err := jwt.VerifyTeamToken(f.svc.d.JWT, tok, &jwt.Expectations{Audience: jwt.AudTeam})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	workshop := []entity.AdminPermission{{Section: rbac.SectionProducts, Access: entity.AccessWrite}}
	admin := []entity.AdminPermission{{Section: rbac.SectionProducts, Access: entity.AccessWrite}, {Section: rbac.SectionOrders, Access: entity.AccessWrite}}

	setRights("member", workshop)
	old := profToken(t, f, 301, "prof-anna", profAnnaTeamSID, 30, false)
	_, err := f.svc.RefreshTeamSession(alpha, old, 30)
	wantCode(t, err, codes.Unauthenticated, "a live token")

	// Sections widened: the swap carries them, the old token stays dead, the swap is single use.
	setRights("member", admin)
	mark(profAnnaTeamSID)
	r, err := f.svc.RefreshTeamSession(alpha, old, 30)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	c := claimsOf(r.GetToken())
	if c.Super || strings.Join(c.Perms, ",") != strings.Join(rbac.EncodePermissions(admin), ",") || c.SessionID == profAnnaTeamSID {
		t.Fatalf("new token: super=%v perms=%v", c.Super, c.Perms)
	}
	if !c.Expires.Equal(claimsOf(old).Expires) {
		t.Fatalf("expiry moved: %v → %v", claimsOf(old).Expires, c.Expires)
	}
	if _, ok, _ := f.st.TeamSession(context.Background(), profAnnaTeamSID, 301, 30); ok {
		t.Fatal("the old session came back")
	}
	if _, ok, _ := f.st.TeamSession(context.Background(), c.SessionID, 301, 30); !ok {
		t.Fatal("the new session is not live")
	}
	_, err = f.svc.RefreshTeamSession(alpha, old, 30)
	wantCode(t, err, codes.Unauthenticated, "the old token twice")

	// Promoted to admin (owner), then back.
	tok := r.GetToken()
	setRights("owner", nil)
	mark(c.SessionID)
	if r, err = f.svc.RefreshTeamSession(alpha, tok, 30); err != nil || !claimsOf(r.GetToken()).Super {
		t.Fatalf("→ owner: %v", err)
	}
	tok = r.GetToken()
	setRights("member", workshop)
	mark(claimsOf(tok).SessionID)
	if r, err = f.svc.RefreshTeamSession(alpha, tok, 30); err != nil || claimsOf(r.GetToken()).Super ||
		strings.Join(claimsOf(r.GetToken()).Perms, ",") != strings.Join(rbac.EncodePermissions(workshop), ",") {
		t.Fatalf("→ member: %v", err)
	}
	tok = r.GetToken()

	// Mid-write before the swap (role written, row not mirrored yet): UNAVAILABLE, nothing spent.
	if _, err := f.st.DB().Exec(`UPDATE team_member SET role = 'owner' WHERE team_id = 30 AND user_id = 301`); err != nil {
		t.Fatal(err)
	}
	mark(claimsOf(tok).SessionID)
	_, err = f.svc.RefreshTeamSession(alpha, tok, 30)
	wantCode(t, err, codes.Unavailable, "role not mirrored yet")
	f.teams.mu.Lock()
	f.teams.disabled["prof-anna"] = true // a toggle's staged row
	f.teams.mu.Unlock()
	_, err = f.svc.RefreshTeamSession(alpha, tok, 30)
	wantCode(t, err, codes.Unavailable, "row staged")

	// Mid-write after the swap: the token carries no rights and its session is ended and marked, so
	// it swaps again once the write settles.
	setRights("owner", nil)
	reads := 0
	orig := f.svc.d.Hooks.TeamAccount
	f.svc.d.Hooks.TeamAccount = func(ctx context.Context, team tenant.Team, handle string) (TeamAccount, bool, error) {
		reads++
		acc, ok, err := orig(ctx, team, handle)
		if reads == 2 {
			acc.Disabled = true
		}
		return acc, ok, err
	}
	r, err = f.svc.RefreshTeamSession(alpha, tok, 30)
	f.svc.d.Hooks.TeamAccount = orig
	if err != nil {
		t.Fatalf("mid-write after the swap: %v", err)
	}
	c = claimsOf(r.GetToken())
	if c.Super || len(c.Perms) != 0 {
		t.Fatalf("mid-write token carries rights: super=%v perms=%v", c.Super, c.Perms)
	}
	if _, ok, _ := f.st.TeamSession(context.Background(), c.SessionID, 301, 30); ok {
		t.Fatal("mid-write session left live")
	}
	if r, err = f.svc.RefreshTeamSession(alpha, r.GetToken(), 30); err != nil || !claimsOf(r.GetToken()).Super {
		t.Fatalf("settled: %v", err)
	}
	tok = r.GetToken()

	// Another team's host, an expired token.
	mark(claimsOf(tok).SessionID)
	_, err = f.svc.RefreshTeamSession(alpha, tok, 31)
	wantCode(t, err, codes.Unauthenticated, "another team's host")
	_, err = f.svc.RefreshTeamSession(alpha, tok, 0)
	wantCode(t, err, codes.Unauthenticated, "a request naming no team")
	f.clock = f.clock.Add(2 * time.Hour)
	_, err = f.svc.RefreshTeamSession(alpha, tok, 30)
	wantCode(t, err, codes.Unauthenticated, "expired")
}
