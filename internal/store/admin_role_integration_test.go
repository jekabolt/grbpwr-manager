package store

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestAdminSetAccountRoleKeepsRights: a role change never rewrites a person's rights. An owner made a
// member again gets back the rights held before the promotion; the fallback grant is only for a row
// with none; and an access write racing a role write is not undone by it (the role write no longer
// reads the rights and writes them back).
func TestAdminSetAccountRoleKeepsRights(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := *testCfg
	cfg.Automigrate = true
	s, err := NewForTest(ctx, cfg)
	require.NoError(t, err)
	defer s.Close()
	adm := s.Admin()

	const user, bare = "set-role-keeps-rights", "set-role-no-rights"
	t.Cleanup(func() {
		_ = adm.DeleteAdmin(context.Background(), user)
		_ = adm.DeleteAdmin(context.Background(), bare)
	})
	mixed := []entity.AdminPermission{
		{Section: "models", Access: entity.AccessRead},
		{Section: "orders", Access: entity.AccessWrite},
	}
	fallback := []entity.AdminPermission{{Section: "tasks", Access: entity.AccessWrite}}
	rights := func(name string) (bool, []entity.AdminPermission) {
		t.Helper()
		acc, err := adm.GetAccountWithPermissions(ctx, name)
		require.NoError(t, err)
		got := append([]entity.AdminPermission(nil), acc.Permissions...)
		sort.Slice(got, func(i, j int) bool { return got[i].Section < got[j].Section })
		return acc.IsSuper, got
	}

	// No row: not found, nothing written.
	found, err := adm.SetAccountRole(ctx, "no-such-admin-row", true, nil)
	require.NoError(t, err)
	require.False(t, found)

	require.NoError(t, adm.AddAccount(ctx, user, "unusable-hash", false, mixed))
	require.NoError(t, adm.SetAccountDisabled(ctx, user, true))

	// Promote: super and enabled; the rows stay for a later return, but the account carries none.
	found, err = adm.SetAccountRole(ctx, user, true, nil)
	require.NoError(t, err)
	require.True(t, found)
	acc, err := adm.GetAccountWithPermissions(ctx, user)
	require.NoError(t, err)
	require.True(t, acc.IsSuper)
	require.False(t, acc.Disabled)
	require.Empty(t, acc.EffectivePermissions())

	// Back to member: the rights from before, not the fallback, not "write everywhere".
	found, err = adm.SetAccountRole(ctx, user, false, fallback)
	require.NoError(t, err)
	require.True(t, found)
	super, got := rights(user)
	require.False(t, super)
	require.Equal(t, mixed, got)

	// A member with no rights at all (a first owner seeded without rows) gets the fallback.
	require.NoError(t, adm.AddAccount(ctx, bare, "unusable-hash", true, nil))
	_, err = adm.SetAccountRole(ctx, bare, false, fallback)
	require.NoError(t, err)
	_, got = rights(bare)
	require.Equal(t, fallback, got)

	// An access write and a role write at once: whatever the order, the access write's rights stand.
	next := []entity.AdminPermission{{Section: "models", Access: entity.AccessWrite}}
	for range 5 {
		require.NoError(t, adm.SetAccountPermissions(ctx, user, false, mixed))
		var wg sync.WaitGroup
		var errA, errR error
		wg.Add(2)
		go func() { defer wg.Done(); errA = adm.SetAccountPermissions(ctx, user, false, next) }()
		go func() { defer wg.Done(); _, errR = adm.SetAccountRole(ctx, user, false, fallback) }()
		wg.Wait()
		require.NoError(t, errA)
		require.NoError(t, errR)
		_, got = rights(user)
		require.Equal(t, next, got)
	}
}
