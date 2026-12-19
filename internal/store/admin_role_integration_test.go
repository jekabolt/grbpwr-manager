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

// TestAdminSetAccountRole: a role write changes the super flag and nothing else. A promotion deletes
// the per-section rows (an owner holds none, so nothing dormant comes back), a step down writes none,
// and the row's disabled / join_pending state is never touched: whoever turned the row off turns it
// on. An access write racing a role write of the same role keeps its rights.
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

	const zoned, bare, joining = "set-role-zoned", "set-role-bare", "set-role-joining"
	t.Cleanup(func() {
		for _, u := range []string{zoned, bare, joining} {
			_ = adm.DeleteAdmin(context.Background(), u)
		}
	})
	mixed := []entity.AdminPermission{
		{Section: "models", Access: entity.AccessRead},
		{Section: "orders", Access: entity.AccessWrite},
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
		return state{acc.IsSuper, acc.Disabled, acc.JoinPending, rows}
	}
	role := func(name string, super bool) {
		t.Helper()
		found, err := adm.SetAccountRole(ctx, name, super)
		require.NoError(t, err)
		require.True(t, found)
	}

	// No row: not found, nothing written.
	found, err := adm.SetAccountRole(ctx, "no-such-admin-row", true)
	require.NoError(t, err)
	require.False(t, found)

	// A member with zones: the same role again changes nothing; admin → team leaves no rows.
	require.NoError(t, adm.AddAccount(ctx, zoned, "unusable-hash", false, mixed))
	role(zoned, false)
	require.Equal(t, state{rows: mixed}, read(zoned))
	role(zoned, true)
	require.Equal(t, state{super: true}, read(zoned), "a promotion drops the rows")
	role(zoned, false)
	require.Equal(t, state{}, read(zoned), "a step down grants nothing")

	// A member with no zones (none is stored as no rows): the same role again and admin → team leave
	// none.
	require.NoError(t, adm.AddAccount(ctx, bare, "unusable-hash", false, nil))
	role(bare, false)
	require.Equal(t, state{}, read(bare))
	role(bare, true)
	role(bare, false)
	require.Equal(t, state{}, read(bare))

	// A row turned off stays off through any role write.
	require.NoError(t, adm.SetAccountDisabled(ctx, zoned, true))
	role(zoned, true)
	role(zoned, false)
	require.Equal(t, state{disabled: true}, read(zoned))
	require.NoError(t, joins.StageJoin(ctx, joining, "unusable-hash", false, mixed))
	role(joining, false)
	require.Equal(t, state{disabled: true, joinPending: true, rows: mixed}, read(joining), "an unfinished join keeps its marker and rights")
	role(joining, true)
	require.Equal(t, state{super: true, disabled: true, joinPending: true}, read(joining))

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
		go func() { defer wg.Done(); _, errR = adm.SetAccountRole(ctx, zoned, false) }()
		wg.Wait()
		require.NoError(t, errA)
		require.NoError(t, errR)
		require.Equal(t, next, read(zoned).rows)
	}
}
