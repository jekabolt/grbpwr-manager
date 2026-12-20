package admin

import (
	"context"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/auth/pwhash"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestLegacyAccountsTeamsMode: the legacy accounts screen's writes (UpdateAccountPermissions,
// SetAccountDisabled, ResetAccountPassword, DeleteAccount, CreateAccount) in teams mode pass the team
// screen's rules before any write — local accounts on, an owner caller, the creator guard (every
// owner while the team has no live creator) — and a rights cut through the old request kills the
// member's live token, as SetTeamMemberAccess does. A removed person is not let back in through it.
// Strict mocks: a refusal touches no admins row.
func TestLegacyAccountsTeamsMode(t *testing.T) {
	w := newWorkspaceWorld(t)
	ph, err := pwhash.New(16, 1000)
	require.NoError(t, err)
	w.s.pwhash = ph
	var credDrops []string
	w.s.SetCredentialsInvalidator(func(h string) { credDrops = append(credDrops, h) })
	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (104, 'dave@x.io', 'dave', 'h', 'active')`,
		`INSERT INTO team_member (team_id, user_id, role, status) VALUES (2, 104, 'owner', 'active')`,
		`INSERT INTO user_session (sid, user_id, team_id, aud) VALUES ('sdav0000000000000000000000000000', 104, 2, 'team'), ('sann0000000000000000000000000000', 101, 2, 'team')`,
	} {
		_, err := w.st.DB().Exec(q)
		require.NoError(t, err)
	}
	acme := tenant.Team{ID: 2, Slug: "acme", Name: "Acme", DBName: "lk_t_acme0001", Status: tenant.StatusActive}
	on := append(feature.DefaultOn(), feature.LocalAccounts)
	as := func(handle string, uid int64, role string, features []feature.Key) context.Context {
		ctx := authsrv.PutAdminUsername(context.Background(), handle)
		ctx = authsrv.PutAdminAuthz(ctx, authsrv.AdminAuthz{Super: role == roleOwner,
			Perms: map[string]entity.AccessLevel{rbac.SectionAccounts: entity.AccessWrite}})
		ctx = authsrv.PutWorkspace(ctx, authsrv.Workspace{Team: acme, Role: role, UserID: uid, Features: features})
		return tenant.With(ctx, acme)
	}
	ann, dave, bob := as("ann", 101, roleOwner, on), as("dave", 104, roleOwner, on), as("bob", 102, roleMember, on)
	tasksRead := []*pb_admin.AdminPermission{{Section: rbac.SectionTasks, Access: pb_admin.AccessLevel_ACCESS_LEVEL_READ}}
	writes := func(ctx context.Context, target string) map[string]error {
		_, upd := w.s.UpdateAccountPermissions(ctx, &pb_admin.UpdateAccountPermissionsRequest{Username: target, Permissions: tasksRead})
		_, dis := w.s.SetAccountDisabled(ctx, &pb_admin.SetAccountDisabledRequest{Username: target, Disabled: true})
		_, del := w.s.DeleteAccount(ctx, &pb_admin.DeleteAccountRequest{Username: target})
		_, rst := w.s.ResetAccountPassword(ctx, resetReq(target))
		return map[string]error{"update": upd, "disable": dis, "delete": del, "reset": rst}
	}
	refusedAll := func(want string, errs map[string]error) {
		t.Helper()
		for name, err := range errs {
			require.Equal(t, want, refusal(err), name)
		}
	}
	live := func(sid string, uid int64) bool {
		t.Helper()
		_, ok, err := w.b.TeamSession(context.Background(), sid, uid, 2)
		require.NoError(t, err)
		return ok
	}

	// local_accounts off: refused (the edge refuses first; the handler holds without it).
	refusedAll("PermissionDenied feature_off", writes(as("ann", 101, roleOwner, feature.DefaultOn()), "carl"))
	_, err = w.s.CreateAccount(as("ann", 101, roleOwner, feature.DefaultOn()), createReq("eve"))
	require.Equal(t, "PermissionDenied feature_off", refusal(err))
	// A member holding accounts write is no owner: people changes are an owner's.
	refusedAll("PermissionDenied owner_only", writes(bob, "carl"))
	_, err = w.s.CreateAccount(bob, createReq("eve"))
	require.Equal(t, "PermissionDenied owner_only", refusal(err))

	// The recorded creator left (no longer a member): no owner changes or removes another owner,
	// through the old screen too, until an operator records a new one.
	_, err = w.st.DB().Exec(`INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (199, 'gone@x.io', 'gone', 'h', 'active')`)
	require.NoError(t, err)
	_, err = w.st.DB().Exec(`UPDATE team SET created_by = 199 WHERE id = 2`)
	require.NoError(t, err)
	refusedAll("PermissionDenied no_creator", writes(ann, "dave"))
	refusedAll("PermissionDenied no_creator", writes(dave, "ann"))
	require.True(t, live("sdav0000000000000000000000000000", 104))

	// The operator records ann as the creator: dave is refused on her, as the creator now.
	_, _, err = w.st.SetTeamCreator(context.Background(), 2, "ann")
	require.NoError(t, err)
	refusedAll("PermissionDenied creator", writes(dave, "ann"))
	require.True(t, live("sann0000000000000000000000000000", 101))

	// A rights cut through the old request is the team screen's staged write: disabled, written,
	// the member's sessions revoked, enabled. carl's old token is refused at once.
	require.True(t, live("scarl000000000000000000000000000", 103))
	cut := []entity.AdminPermission{{Section: rbac.SectionTasks, Access: entity.AccessRead}}
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "carl").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "carl"},
		Permissions: []entity.AdminPermission{{Section: rbac.SectionFiles, Access: entity.AccessWrite}}}, nil).Once()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "carl").Return(&entity.Admin{Username: "carl"}, nil).Once()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "carl", true).Return(nil).Once()
	w.adm.EXPECT().SetAccountPermissions(mock.Anything, "carl", false, cut).Return(nil).Once()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "carl").Return(&entity.Admin{Username: "carl", Disabled: true}, nil).Once()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "carl", false).Return(nil).Once()
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "carl").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "carl"},
		Permissions: cut}, nil).Once()
	res, err := w.s.UpdateAccountPermissions(ann, &pb_admin.UpdateAccountPermissionsRequest{Username: "carl", Permissions: tasksRead})
	require.NoError(t, err)
	require.Equal(t, "carl", res.Account.Username)
	require.False(t, live("scarl000000000000000000000000000", 103), "the old token must die with the rights cut")
	require.Contains(t, credDrops, "carl", "a legacy token of the old rights is refused at once")
	require.Equal(t, 1, w.count(t, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action = 'member_access'`))

	// The creator demotes another owner through the old request: the role change (sessions
	// revoked, never the last working owner), then the rights as a member's.
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "dave").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "dave", IsSuper: true}}, nil).Once()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "ann").Return(&entity.Admin{Username: "ann", IsSuper: true}, nil).Once()
	w.adm.EXPECT().SetAccountRole(mock.Anything, "dave", false, mock.Anything).Return(true, nil).Once()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "dave").Return(&entity.Admin{Username: "dave"}, nil).Once()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "dave", true).Return(nil).Once()
	w.adm.EXPECT().SetAccountPermissions(mock.Anything, "dave", false, cut).Return(nil).Once()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "dave").Return(&entity.Admin{Username: "dave", Disabled: true}, nil).Once()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "dave", false).Return(nil).Once()
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "dave").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "dave"}, Permissions: cut}, nil).Once()
	_, err = w.s.UpdateAccountPermissions(ann, &pb_admin.UpdateAccountPermissionsRequest{Username: "dave", Permissions: tasksRead})
	require.NoError(t, err)
	require.False(t, live("sdav0000000000000000000000000000", 104))
	require.Contains(t, credDrops, "dave", "a legacy token of the old role is refused at once")
	var role string
	require.NoError(t, w.st.DB().Get(&role, `SELECT role FROM team_member WHERE team_id = 2 AND user_id = 104`))
	require.Equal(t, roleMember, role)

	// The creator alone may not leave the team ownerless through the old request either.
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "ann").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "ann", IsSuper: true}}, nil).Once()
	_, err = w.s.UpdateAccountPermissions(ann, &pb_admin.UpdateAccountPermissionsRequest{Username: "ann", Permissions: tasksRead})
	require.Equal(t, "FailedPrecondition last_owner", refusal(err))

	// Delete of a member: removed from the team (membership and sessions), then the admins row.
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "bob").Return(&entity.AdminAccount{Admin: entity.Admin{Username: "bob"}}, nil).Twice()
	w.adm.EXPECT().GetAdminByUsername(mock.Anything, "bob").Return(&entity.Admin{Username: "bob"}, nil).Once()
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "bob", true).Return(nil).Once()
	w.adm.EXPECT().DeleteAdmin(mock.Anything, "bob").Return(nil).Once()
	_, err = w.s.DeleteAccount(ann, &pb_admin.DeleteAccountRequest{Username: "bob"})
	require.NoError(t, err)
	require.False(t, live("sbob0000000000000000000000000000", 102))
	require.Equal(t, 0, w.count(t, `SELECT COUNT(*) FROM team_member WHERE team_id = 2 AND user_id = 102 AND status = 'active'`))
	require.Equal(t, 1, w.count(t, `SELECT COUNT(*) FROM platform_audit WHERE team_id = 2 AND action = 'member_remove'`))

	// bob is removed: the old screen does not let him back in — no enable, no rights, no password
	// (only a new invite brings him back). A disable is still written.
	bobRow := &entity.AdminAccount{Admin: entity.Admin{Username: "bob", Disabled: true}}
	w.adm.EXPECT().GetAccountWithPermissions(mock.Anything, "bob").Return(bobRow, nil).Times(5)
	_, err = w.s.SetAccountDisabled(ann, &pb_admin.SetAccountDisabledRequest{Username: "bob", Disabled: false})
	require.Equal(t, "NotFound not_member", refusal(err))
	_, err = w.s.UpdateAccountPermissions(ann, &pb_admin.UpdateAccountPermissionsRequest{Username: "bob", Permissions: tasksRead})
	require.Equal(t, "NotFound not_member", refusal(err))
	_, err = w.s.ResetAccountPassword(ann, resetReq("bob"))
	require.Equal(t, "NotFound not_member", refusal(err))
	w.adm.EXPECT().SetAccountDisabled(mock.Anything, "bob", true).Return(nil).Once()
	_, err = w.s.SetAccountDisabled(ann, &pb_admin.SetAccountDisabledRequest{Username: "bob", Disabled: true})
	require.NoError(t, err)
}
