package admin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/internal/tenantbind"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTeamMemberLinkStyles(t *testing.T) {
	original := platformurl.WorkspaceStyle
	t.Cleanup(func() { platformurl.WorkspaceStyle = original })
	s := &Server{}
	s.SetPlatform(nil, platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: strings.Repeat("p", 32)})
	join := platformstore.TeamJoinLink{TeamID: 7, Gen: 2, Nonce: []byte("nonce")}

	platformurl.WorkspaceStyle = platformurl.SubdomainStyle
	require.Equal(t, "https://acme.beta.lekalo.studio/join#token=invite", s.inviteLink("acme", "invite"))
	require.Equal(t, "https://acme.beta.lekalo.studio/", s.teamHomeLink("acme"))
	require.Contains(t, s.teamJoinLink("acme", join), "https://acme.beta.lekalo.studio/join#link=")

	platformurl.WorkspaceStyle = platformurl.PathStyle
	require.Equal(t, "https://beta.lekalo.studio/acme/join#token=invite", s.inviteLink("acme", "invite"))
	require.Equal(t, "https://beta.lekalo.studio/acme/", s.teamHomeLink("acme"))
	require.Contains(t, s.teamJoinLink("acme", join), "https://beta.lekalo.studio/acme/join#link=")
}

func TestUnitDefaultInvitePermissions(t *testing.T) {
	perms := DefaultInvitePermissions([]feature.Key{feature.Products, feature.Orders})
	got := map[string]entity.AccessLevel{}
	for _, p := range perms {
		got[p.Section] = p.Access
	}
	require.NotContains(t, got, rbac.SectionProducts, "the shop is not in the workshop grant")
	require.NotContains(t, got, rbac.SectionOrders, "the shop is not in the workshop grant")
	require.Equal(t, entity.AccessWrite, got[rbac.SectionDictionaries], "core sections are always granted")
	require.NotContains(t, got, rbac.SectionAccounts, "accounts is never a default grant")
	require.NotContains(t, got, rbac.SectionPromo, "a switched-off feature's section is not granted")
	for s := range got {
		require.True(t, rbac.ValidSection(s))
	}
}

// TestUnitNewMemberGrant: one place decides a new member's rights. Today it is write everywhere;
// the workshop grant (shared sections + workshop with costing + dictionaries, no shop, no money) is
// one line away, and on a team without a shop both give the same set.
func TestUnitNewMemberGrant(t *testing.T) {
	keys := func(perms []entity.AdminPermission) []string {
		out := make([]string, 0, len(perms))
		for _, p := range perms {
			require.Equal(t, entity.AccessWrite, p.Access)
			out = append(out, p.Section)
		}
		return out
	}
	sectionKeys := func(on []feature.Key) []string {
		var out []string
		for _, sec := range teamSections(on) {
			out = append(out, sec.Key)
		}
		return out
	}
	var all []feature.Key
	for _, info := range feature.Catalog() {
		all = append(all, info.Key)
	}

	orig := newMemberGrant
	t.Cleanup(func() { newMemberGrant = orig })
	// The value in force today.
	require.Equal(t, grantWorkshop, orig, "shared + workshop with costing; no shop, no money")

	newMemberGrant = grantEverything
	require.Equal(t, sectionKeys(all), keys(DefaultInvitePermissions(all)))

	for _, sec := range grantWorkshop {
		require.True(t, rbac.ValidSection(sec), sec)
	}
	newMemberGrant = grantWorkshop
	shop := keys(DefaultInvitePermissions(all))
	for _, sec := range []string{rbac.SectionProducts, rbac.SectionOrders, rbac.SectionMembership, rbac.SectionSettings,
		rbac.SectionAnalytics, rbac.SectionAccounting, rbac.SectionAccounts} {
		require.NotContains(t, shop, sec)
	}
	require.Contains(t, shop, rbac.SectionCosting)
	require.Equal(t, sectionKeys(feature.DefaultOn()), keys(DefaultInvitePermissions(feature.DefaultOn())),
		"a team without a shop: the workshop grant is its whole set")
	require.Len(t, keys(DefaultInvitePermissions(feature.DefaultOn())), 10)

	// Migration 0030 narrows old open invites to this same list: they must not drift apart.
	raw, err := os.ReadFile("../../platformstore/sql/0030_open_invites_workshop.sql")
	require.NoError(t, err)
	in := strings.SplitN(strings.SplitN(string(raw), "jt.section IN (", 2)[1], ")", 2)[0]
	var listed []string
	for _, q := range strings.Split(in, ",") {
		listed = append(listed, strings.Trim(strings.TrimSpace(q), "'"))
	}
	require.ElementsMatch(t, rbac.WorkshopSections, listed, "0030's workshop list = rbac.WorkshopSections")
}

func TestUnitInviteRef(t *testing.T) {
	pep := strings.Repeat("p", 32)
	a, b := InviteRef(pep, 41), InviteRef(pep, 42)
	require.Len(t, a, inviteRefLen)
	require.NotEqual(t, a, b)
	require.Equal(t, a, InviteRef(pep, 41), "stable")
	require.NotEqual(t, a, InviteRef(strings.Repeat("q", 32), 41), "keyed by the pepper")
	require.NotContains(t, a, "41")
}

func TestTeamMembersOff(t *testing.T) {
	adm := mocks.NewMockAdmin(t)
	adm.EXPECT().ListAccounts(mock.Anything).Return([]entity.AdminAccount{
		{Admin: entity.Admin{Username: "boss", IsSuper: true}}, {Admin: entity.Admin{Username: "kim"}},
		{Admin: entity.Admin{Username: "gone", Disabled: true}},
	}, nil)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Admin().Return(adm)
	s := &Server{repo: repo}
	ctx := authsrv.PutAdminUsername(context.Background(), "kim")
	// The edge's old rd(accounts) gate now lives in the handler (TestTeamMembersOffGate).
	ctx = authsrv.PutAdminAuthz(ctx, authsrv.AdminAuthz{Perms: map[string]entity.AccessLevel{rbac.SectionAccounts: entity.AccessRead}})
	res, err := s.ListTeamMembers(ctx, &pb_admin.ListTeamMembersRequest{})
	require.NoError(t, err)
	require.Len(t, res.Members, 2)
	require.Equal(t, "owner", res.Members[0].Role)
	require.True(t, res.Members[1].You)
	require.Empty(t, res.Invites)
	_, err = s.InviteTeamMember(ctx, &pb_admin.InviteTeamMemberRequest{Email: "a@x.io"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, "teams_off", status.Convert(err).Message())
}

const membersDB = "admin_members_cp_test"

func membersDSN(t *testing.T, db string) string {
	t.Helper()
	host := os.Getenv("MYSQL_HOST")
	if host == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CI set but MYSQL_HOST empty")
		}
		t.Skip("no test MySQL (run through test-db.sh)")
	}
	port := os.Getenv("MYSQL_PORT")
	if port == "" {
		port = "3306"
	}
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s", os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), host, port, db)
}

func membersStore(t *testing.T) *platformstore.Store {
	t.Helper()
	d := membersDSN(t, membersDB)
	require.NoError(t, testdbguard.CheckMySQLDSN(d))
	root, err := sql.Open("mysql", membersDSN(t, ""))
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	for _, q := range []string{"DROP DATABASE IF EXISTS `" + membersDB + "`", "CREATE DATABASE `" + membersDB + "` CHARACTER SET utf8mb4"} {
		_, err := root.Exec(q)
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		if r, err := sql.Open("mysql", membersDSN(t, "")); err == nil {
			_, _ = r.Exec("DROP DATABASE IF EXISTS `" + membersDB + "`")
			_ = r.Close()
		}
	})
	ctx := context.Background()
	st, err := platformstore.Open(ctx, d)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.EnsureTeamOne(ctx, "grbpwr_test", []platformstore.TeamOneAdmin{{Username: "boss", PasswordHash: "h", Super: true}}))
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES
 (101, 'ann@x.io', 'ann', 'h', 'active'), (102, 'bob@x.io', 'bob', 'h', 'active'), (103, 'carl@x.io', 'carl', 'h', 'active')`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (2, 'acme', 'Acme', 'lk_t_acme0001', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 101, 'owner', 'active'), (2, 102, 'member', 'active'), (2, 103, 'member', 'active')`,
		`INSERT INTO user_session (sid, user_id, team_id, aud) VALUES ('sbob0000000000000000000000000000', 102, 2, 'team'), ('scarl000000000000000000000000000', 103, 2, 'team')`,
	} {
		_, err := st.DB().Exec(q)
		require.NoError(t, err)
	}
	return st
}

func TestTeamMembersFlow(t *testing.T) {
	st := membersStore(t)
	cfg := platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: strings.Repeat("p", 32)}
	b, err := tenantbind.New(tenant.TeamOne("grbpwr_test"))
	require.NoError(t, err)
	b.UsePlatform(st, cfg)

	adm := mocks.NewMockAdmin(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Admin().Return(adm).Maybe()
	// The list reads each member's grants from the team database (teams W); none here.
	adm.EXPECT().ListAccounts(mock.Anything).Return(nil, nil).Maybe()
	s := &Server{repo: repo}
	s.SetSessionInvalidator(b.InvalidateSession)
	s.SetPlatform(st, cfg) // after the invalidator: SetPlatform keeps it
	require.NotNil(t, s.platform.invalidateSession)

	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	as := func(handle string, uid int64, role string) context.Context {
		ctx := authsrv.PutAdminUsername(context.Background(), handle)
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: acme, Role: role, UserID: uid, Features: []feature.Key{feature.Products}})
		return tenant.With(ctx, acme)
	}
	ann, bob := as("ann", 101, "owner"), as("bob", 102, "member")
	// A request approved by the link is a member, never an owner (Codex on #183, finding 2a).
	_, err = s.ApproveTeamJoinRequest(ann, &pb_admin.ApproveTeamJoinRequestRequest{RequestRef: "any", Role: "owner"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, "bad_role", status.Convert(err).Message())
	msg := func(err error) string { return status.Code(err).String() + " " + status.Convert(err).Message() }

	// A member cannot make an owner, by invite or by role.
	_, err = s.InviteTeamMember(bob, &pb_admin.InviteTeamMemberRequest{Email: "x@x.io", Role: "owner"})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	_, err = s.SetTeamMemberRole(bob, &pb_admin.SetTeamMemberRoleRequest{Username: "bob", Role: "owner"})
	require.Equal(t, "PermissionDenied owner_only", msg(err))

	inv, err := s.InviteTeamMember(ann, &pb_admin.InviteTeamMemberRequest{Email: " New@X.io ", Role: "member"})
	require.NoError(t, err)
	require.Equal(t, "new@x.io", inv.Invite.Email)
	require.Len(t, inv.Invite.InviteRef, inviteRefLen)
	require.Equal(t, "pending", inv.Invite.Status)
	var payload string
	require.NoError(t, st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = 'new@x.io' ORDER BY id DESC LIMIT 1`))
	require.Contains(t, payload, "https://acme.beta.lekalo.studio/join#token=")
	require.NotContains(t, payload, `"code"`)
	// No name set: the letter has no «invited by» at all — never the login or the handle.
	require.NotContains(t, payload, `"from"`)
	// With a name set, the letter is «invited by» the name.
	_, err = st.DB().Exec(`UPDATE platform_user SET first_name = 'Ann', last_name = 'Tester' WHERE id = 101`)
	require.NoError(t, err)
	named, err := s.InviteTeamMember(ann, &pb_admin.InviteTeamMemberRequest{Email: "named@x.io", Role: "member"})
	require.NoError(t, err)
	require.NoError(t, st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = 'named@x.io' ORDER BY id DESC LIMIT 1`))
	require.Contains(t, payload, `"from": "Ann Tester"`)
	_, err = s.RevokeTeamInvite(ann, &pb_admin.RevokeTeamInviteRequest{InviteRef: named.Invite.InviteRef})
	require.NoError(t, err)
	var perms string
	require.NoError(t, st.DB().Get(&perms, `SELECT permissions FROM team_invite WHERE email = 'new@x.io'`))
	require.NotContains(t, perms, `"products"`, "the workshop grant has no shop")
	require.Contains(t, perms, `"dictionaries"`)
	require.NotContains(t, perms, `"accounts"`)

	list, err := s.ListTeamMembers(ann, &pb_admin.ListTeamMembersRequest{})
	require.NoError(t, err)
	require.Len(t, list.Members, 3)
	require.Len(t, list.Invites, 1)
	require.Equal(t, inv.Invite.InviteRef, list.Invites[0].InviteRef)
	for _, m := range list.Members {
		require.Equal(t, m.Username == "ann", m.You)
		require.False(t, m.Creator, "a team with no recorded creator marks nobody")
		require.False(t, m.Guarded, "no recorded creator: nobody guarded (%s)", m.Username)
	}
	// The creator is marked in the list, for every viewer; only the creator is guarded now. The rest
	// of the flow runs with ann as the recorded creator.
	_, err = st.DB().Exec(`UPDATE team SET created_by = 101 WHERE id = 2`)
	require.NoError(t, err)
	list, err = s.ListTeamMembers(ann, &pb_admin.ListTeamMembersRequest{})
	require.NoError(t, err)
	for _, m := range list.Members {
		require.Equal(t, m.Username == "ann", m.Creator, m.Username)
		require.Equal(t, m.Username == "ann", m.Guarded, m.Username)
	}

	var before, after string
	require.NoError(t, st.DB().Get(&before, `SELECT token_hash FROM team_invite WHERE email = 'new@x.io'`))
	_, err = s.ResendTeamInvite(ann, &pb_admin.ResendTeamInviteRequest{InviteRef: inv.Invite.InviteRef})
	require.NoError(t, err)
	require.NoError(t, st.DB().Get(&after, `SELECT token_hash FROM team_invite WHERE email = 'new@x.io'`))
	require.NotEqual(t, before, after, "resend kills the old token")

	// The invite's access changes in place: no letter, the link and its expiry stay; the list shows
	// the rights. The request is the whole new access, owner only, inside the team's sections.
	ref := inv.Invite.InviteRef
	letters := func() int {
		var n int
		require.NoError(t, st.DB().Get(&n, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'new@x.io'`))
		return n
	}
	sent := letters()
	var expBefore, expAfter, tokAfter string
	require.NoError(t, st.DB().Get(&expBefore, `SELECT CAST(expires_at AS CHAR) FROM team_invite WHERE email = 'new@x.io'`))
	readProducts := []*pb_admin.AdminPermission{{Section: rbac.SectionProducts, Access: pb_admin.AccessLevel_ACCESS_LEVEL_READ}}
	_, err = s.SetTeamInviteAccess(bob, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref, Permissions: readProducts})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	_, err = s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref, Role: "owner", Permissions: readProducts})
	require.Equal(t, "InvalidArgument owner_full", msg(err))
	_, err = s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref, Role: "boss"})
	require.Equal(t, "InvalidArgument bad_role", msg(err))
	_, err = s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref,
		Permissions: []*pb_admin.AdminPermission{{Section: rbac.SectionAccounts, Access: pb_admin.AccessLevel_ACCESS_LEVEL_WRITE}}})
	require.Equal(t, "InvalidArgument "+errKeyBadSect, msg(err))
	_, err = s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: "nope", Permissions: readProducts})
	require.Equal(t, "NotFound invite_not_found", msg(err))
	changed, err := s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref, Permissions: readProducts})
	require.NoError(t, err)
	require.Equal(t, "member", changed.Invite.Role)
	require.Equal(t, ref, changed.Invite.InviteRef)
	require.Len(t, changed.Invite.Permissions, 1)
	require.Equal(t, rbac.SectionProducts, changed.Invite.Permissions[0].Section)
	require.Equal(t, pb_admin.AccessLevel_ACCESS_LEVEL_READ, changed.Invite.Permissions[0].Access)
	list, err = s.ListTeamMembers(ann, &pb_admin.ListTeamMembersRequest{})
	require.NoError(t, err)
	require.Len(t, list.Invites, 1)
	require.Equal(t, changed.Invite.Permissions, list.Invites[0].Permissions)
	require.Equal(t, sent, letters(), "an access change sends no letter")
	require.NoError(t, st.DB().Get(&expAfter, `SELECT CAST(expires_at AS CHAR) FROM team_invite WHERE email = 'new@x.io'`))
	require.NoError(t, st.DB().Get(&tokAfter, `SELECT token_hash FROM team_invite WHERE email = 'new@x.io'`))
	require.Equal(t, expBefore, expAfter, "an access change keeps the expiry")
	require.Equal(t, after, tokAfter, "an access change keeps the link")
	// An owner invite carries no rights; the audit has one line per change.
	owner, err := s.SetTeamInviteAccess(ann, &pb_admin.SetTeamInviteAccessRequest{InviteRef: ref, Role: "owner"})
	require.NoError(t, err)
	require.Equal(t, "owner", owner.Invite.Role)
	require.Empty(t, owner.Invite.Permissions)
	var accessAudits int
	require.NoError(t, st.DB().Get(&accessAudits, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action = 'member_invite_access'`))
	require.Equal(t, 2, accessAudits)
	// Every people change is owner only: a member with accounts rights still cannot invite, resend,
	// revoke or remove.
	_, err = s.InviteTeamMember(bob, &pb_admin.InviteTeamMemberRequest{Email: "y@x.io", Role: "member"})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	_, err = s.ResendTeamInvite(bob, &pb_admin.ResendTeamInviteRequest{InviteRef: inv.Invite.InviteRef})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	_, err = s.RevokeTeamInvite(bob, &pb_admin.RevokeTeamInviteRequest{InviteRef: inv.Invite.InviteRef})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	_, err = s.RemoveTeamMember(bob, &pb_admin.RemoveTeamMemberRequest{Username: "carl"})
	require.Equal(t, "PermissionDenied owner_only", msg(err))
	// Listing stays open to the member.
	_, err = s.ListTeamMembers(bob, &pb_admin.ListTeamMembersRequest{})
	require.NoError(t, err)

	_, err = s.RevokeTeamInvite(ann, &pb_admin.RevokeTeamInviteRequest{InviteRef: inv.Invite.InviteRef})
	require.NoError(t, err)
	_, err = s.RevokeTeamInvite(ann, &pb_admin.RevokeTeamInviteRequest{InviteRef: inv.Invite.InviteRef})
	require.Equal(t, codes.NotFound, status.Code(err))

	// The last owner can never be removed or demoted.
	_, err = s.RemoveTeamMember(ann, &pb_admin.RemoveTeamMemberRequest{Username: "ann"})
	require.Equal(t, "FailedPrecondition last_owner", msg(err))
	_, err = s.SetTeamMemberRole(ann, &pb_admin.SetTeamMemberRoleRequest{Username: "ann", Role: "member"})
	require.Equal(t, "FailedPrecondition last_owner", msg(err))

	// Removal: the old token's session is refused on the very next check (edge cache dropped).
	ctx := context.Background()
	role, live, err := b.TeamSession(ctx, "sbob0000000000000000000000000000", 102, 2)
	require.NoError(t, err)
	require.True(t, live)
	require.Equal(t, "member", role)
	adm.EXPECT().GetAdminByUsername(mock.Anything, "bob").Return(&entity.Admin{Username: "bob"}, nil).Once()
	adm.EXPECT().SetAccountDisabled(mock.Anything, "bob", true).Return(nil).Once()
	_, err = s.RemoveTeamMember(ann, &pb_admin.RemoveTeamMemberRequest{Username: "bob"})
	require.NoError(t, err)
	_, live, err = b.TeamSession(ctx, "sbob0000000000000000000000000000", 102, 2)
	require.NoError(t, err)
	require.False(t, live, "removed member's token must be refused at once")

	// Role change: carl becomes owner, his session dies so the new claims apply.
	_, live, _ = b.TeamSession(ctx, "scarl000000000000000000000000000", 103, 2)
	require.True(t, live)
	adm.EXPECT().SetAccountRole(mock.Anything, "carl", true, []entity.AdminPermission(nil)).Return(true, nil).Once()
	_, err = s.SetTeamMemberRole(ann, &pb_admin.SetTeamMemberRoleRequest{Username: "carl", Role: "owner"})
	require.NoError(t, err)
	_, live, _ = b.TeamSession(ctx, "scarl000000000000000000000000000", 103, 2)
	require.False(t, live, "re-roled member's token must be refused at once")

	// carl's team-side row did not become super (the mirror write failed): he is no working owner,
	// so ann cannot step down yet.
	adm.EXPECT().GetAdminByUsername(mock.Anything, "carl").Return(&entity.Admin{Username: "carl"}, nil).Once()
	_, err = s.SetTeamMemberRole(ann, &pb_admin.SetTeamMemberRoleRequest{Username: "ann", Role: "member"})
	require.Equal(t, "FailedPrecondition last_owner", msg(err))
	// A retry with the role carl already has repairs his row instead of answering "same role" (no
	// owner leaves: the working owners are not read).
	adm.EXPECT().SetAccountRole(mock.Anything, "carl", true, []entity.AdminPermission(nil)).Return(true, nil).Once()
	_, err = s.SetTeamMemberRole(ann, &pb_admin.SetTeamMemberRoleRequest{Username: "carl", Role: "owner"})
	require.NoError(t, err)

	// With carl a confirmed owner, ann may step down. The role write carries the new member's grant
	// as the fallback for a row with no sections (the store writes it under the row lock only then),
	// and nothing else: no rights write, no enable (the mock is strict: no SetAccountDisabled).
	adm.EXPECT().GetAdminByUsername(mock.Anything, "carl").Return(&entity.Admin{Username: "carl", IsSuper: true}, nil).Once()
	adm.EXPECT().SetAccountRole(mock.Anything, "ann", false, mock.MatchedBy(func(fb []entity.AdminPermission) bool {
		if len(fb) == 0 {
			return false
		}
		for _, p := range fb {
			if !slices.Contains(rbac.WorkshopSections, p.Section) || p.Access != entity.AccessWrite {
				return false
			}
		}
		return true
	})).Return(true, nil).Once()
	_, err = s.SetTeamMemberRole(ann, &pb_admin.SetTeamMemberRoleRequest{Username: "ann", Role: "member"})
	require.NoError(t, err)

	var audits int
	require.NoError(t, st.DB().Get(&audits, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action LIKE 'member_%'`))
	require.Equal(t, 10, audits) // invite ×2, resend, invite access ×2, revoke ×2, remove, role ×2 (the repair is not a change)
}

// Only the team's own owner (or an entered operator) turns the join link on or off: a member of
// the team, the owner of another team (their token is for their own team) and a token that claims
// the owner role for someone who is not an owner of this team are all refused, and the team's link
// stays off. Reading the state is the owner's too, and gives no link while it is off.
func TestTeamJoinLinkToggleRights(t *testing.T) {
	st := membersStore(t)
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dan@x.io', 'dan', 'h', 'active')`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES (3, 'other', 'Other', 'lk_t_other001', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (3, 104, 'owner', 'active')`,
	} {
		_, err := st.DB().Exec(q)
		require.NoError(t, err)
	}
	s := &Server{}
	s.SetPlatform(st, platformstore.Config{BaseDomain: "beta.lekalo.studio", TokenPepper: strings.Repeat("p", 32)})

	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	other := tenant.Team{ID: 3, Slug: "other", Name: "Other", DBName: "lk_t_other001", Status: tenant.StatusActive}
	as := func(team tenant.Team, handle string, uid int64, role string) context.Context {
		ctx := authsrv.PutAdminUsername(context.Background(), handle)
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: team, Role: role, UserID: uid, Features: []feature.Key{feature.Products}})
		return tenant.With(ctx, team)
	}
	ann, bob := as(acme, "ann", 101, "owner"), as(acme, "bob", 102, "member")
	danOther, danForged := as(other, "dan", 104, "owner"), as(acme, "dan", 104, "owner")
	acmeOn := func() bool {
		var on int
		require.NoError(t, st.DB().Get(&on, `SELECT COALESCE(MAX(enabled), 0) FROM team_join_link WHERE team_id = 2`))
		return on == 1
	}
	on := &pb_admin.SetTeamJoinLinkEnabledRequest{Enabled: true}

	_, err := s.GetTeamJoinLink(bob, &pb_admin.GetTeamJoinLinkRequest{})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "a member reading the link")
	got, err := s.GetTeamJoinLink(ann, &pb_admin.GetTeamJoinLinkRequest{})
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.Empty(t, got.Link)

	_, err = s.SetTeamJoinLinkEnabled(bob, on)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "a member")
	_, err = s.SetTeamJoinLinkEnabled(danForged, on)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "an owner role claimed for a non-owner")
	require.False(t, acmeOn())

	// The other team's owner changes only their own team's link.
	res, err := s.SetTeamJoinLinkEnabled(danOther, on)
	require.NoError(t, err)
	require.True(t, res.Enabled)
	require.False(t, acmeOn(), "another team's owner turned acme's link on")

	res, err = s.SetTeamJoinLinkEnabled(ann, on)
	require.NoError(t, err)
	require.True(t, res.Enabled)
	require.NotEmpty(t, res.Link)
	require.True(t, acmeOn())
	_, err = s.SetTeamJoinLinkEnabled(bob, &pb_admin.SetTeamJoinLinkEnabledRequest{Enabled: false})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "a member turning it off")
	_, err = s.SetTeamJoinLinkEnabled(danOther, &pb_admin.SetTeamJoinLinkEnabledRequest{Enabled: false})
	require.NoError(t, err)
	require.True(t, acmeOn(), "another team's owner turned acme's link off")
}
