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

// TestAdminSetAccountRole: a role write changes the super flag and never turns a row on. A promotion
// keeps the per-section rows behind the flag (the account carries none), a step down gives them back,
// a step down of a row with no rows (invited straight as an owner) writes the fallback grant, and a
// member written as a member again keeps what they have ("no access" included). An access write racing
// a step down keeps its rights.
func TestAdminSetAccountRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := *testCfg
	cfg.Automigrate = true
	s, err := NewForTest(ctx, cfg)
	require.NoError(t, err)
	defer s.Close()
	adm := s.Admin()
	joins, ok := adm.(interface {
		StageJoin(ctx context.Context, username, pwHash string, isSuper bool, perms []entity.AdminPermission) error
	})
	require.True(t, ok)

	const zoned, bare, invited, joining, raced = "set-role-zoned", "set-role-bare", "set-role-invited", "set-role-joining", "set-role-raced"
	t.Cleanup(func() {
		for _, u := range []string{zoned, bare, invited, joining, raced} {
			_ = adm.DeleteAdmin(context.Background(), u)
		}
	})
	mixed := []entity.AdminPermission{
		{Section: "models", Access: entity.AccessRead},
		{Section: "orders", Access: entity.AccessWrite},
	}
	workshop := []entity.AdminPermission{
		{Section: "materials", Access: entity.AccessWrite},
		{Section: "tasks", Access: entity.AccessWrite},
	}
	type state struct {
		super, disabled, joinPending bool
		rows                         []entity.AdminPermission
	}
	read := func(name string) state {
		t.Helper()
		acc, err := adm.GetAccountWithPermissions(ctx, name)
		require.NoError(t, err)
		rows := append([]entity.AdminPermission(nil), acc.Permissions...)
		sort.Slice(rows, func(i, j int) bool { return rows[i].Section < rows[j].Section })
		if acc.IsSuper {
			require.Empty(t, acc.EffectivePermissions(), "an owner's kept rows reach the account")
		}
		return state{acc.IsSuper, acc.Disabled, acc.JoinPending, rows}
	}
	role := func(name string, super bool) {
		t.Helper()
		found, err := adm.SetAccountRole(ctx, name, super, workshop)
		require.NoError(t, err)
		require.True(t, found)
	}

	// No row: not found, nothing written.
	found, err := adm.SetAccountRole(ctx, "no-such-admin-row", true, workshop)
	require.NoError(t, err)
	require.False(t, found)

	// A member with zones: the same role again changes nothing; admin keeps them behind the flag;
	// admin → team gives exactly them back.
	require.NoError(t, adm.AddAccount(ctx, zoned, "unusable-hash", false, mixed))
	role(zoned, false)
	require.Equal(t, state{rows: mixed}, read(zoned))
	role(zoned, true)
	require.Equal(t, state{super: true, rows: mixed}, read(zoned), "a promotion keeps the rows")
	role(zoned, true)
	require.Equal(t, state{super: true, rows: mixed}, read(zoned))
	role(zoned, false)
	require.Equal(t, state{rows: mixed}, read(zoned), "a step down gives the rows back")
	role(zoned, false)
	require.Equal(t, state{rows: mixed}, read(zoned))

	// A member with no zones written as a member again stays with none: no fallback without a step
	// down.
	require.NoError(t, adm.AddAccount(ctx, bare, "unusable-hash", false, nil))
	role(bare, false)
	require.Equal(t, state{}, read(bare))

	// Invited straight as an owner (no rows): the step down writes the fallback; a second step down
	// (the row is no longer super) writes nothing more.
	require.NoError(t, adm.AddAccount(ctx, invited, "unusable-hash", true, nil))
	role(invited, false)
	require.Equal(t, state{rows: workshop}, read(invited))
	role(invited, false)
	require.Equal(t, state{rows: workshop}, read(invited))
	// No fallback given: none written.
	require.NoError(t, adm.SetAccountPermissions(ctx, invited, true, nil))
	found, err = adm.SetAccountRole(ctx, invited, false, nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, state{}, read(invited))

	// A row turned off stays off through any role write, its zones kept.
	require.NoError(t, adm.SetAccountDisabled(ctx, zoned, true))
	role(zoned, true)
	role(zoned, false)
	require.Equal(t, state{disabled: true, rows: mixed}, read(zoned))
	require.NoError(t, joins.StageJoin(ctx, joining, "unusable-hash", false, mixed))
	role(joining, false)
	require.Equal(t, state{disabled: true, joinPending: true, rows: mixed}, read(joining), "an unfinished join keeps its marker and rights")
	role(joining, true)
	require.Equal(t, state{super: true, disabled: true, joinPending: true, rows: mixed}, read(joining))

	// An access write and a same-role write at once: whatever the order, the access write's rights
	// stand.
	require.NoError(t, adm.SetAccountDisabled(ctx, zoned, false))
	next := []entity.AdminPermission{{Section: "models", Access: entity.AccessWrite}}
	for range 5 {
		require.NoError(t, adm.SetAccountPermissions(ctx, zoned, false, mixed))
		var wg sync.WaitGroup
		var errA, errR error
		wg.Add(2)
		go func() { defer wg.Done(); errA = adm.SetAccountPermissions(ctx, zoned, false, next) }()
		go func() { defer wg.Done(); _, errR = adm.SetAccountRole(ctx, zoned, false, workshop) }()
		wg.Wait()
		require.NoError(t, errA)
		require.NoError(t, errR)
		require.Equal(t, next, read(zoned).rows)
	}

	// A step down and an access write at once, on an owner with no rows (the fallback path) and on one
	// with kept rows: whatever the order, the access write's rights stand, never the fallback or the
	// kept rows, and never a mix.
	require.NoError(t, adm.AddAccount(ctx, raced, "unusable-hash", true, nil))
	for i := range 10 {
		kept := []entity.AdminPermission(nil)
		if i%2 == 1 {
			kept = mixed
		}
		require.NoError(t, adm.SetAccountPermissions(ctx, raced, false, kept))
		_, err := adm.SetAccountRole(ctx, raced, true, nil)
		require.NoError(t, err)
		var wg sync.WaitGroup
		var errA, errR error
		wg.Add(2)
		go func() { defer wg.Done(); errA = adm.SetAccountPermissions(ctx, raced, false, next) }()
		go func() { defer wg.Done(); _, errR = adm.SetAccountRole(ctx, raced, false, workshop) }()
		wg.Wait()
		require.NoError(t, errA)
		require.NoError(t, errR)
		require.Equal(t, state{rows: next}, read(raced), "round %d", i)
	}
}
