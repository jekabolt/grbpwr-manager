package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestAdminSetDisabledSameValue: setting an account to the state it is already in is a no-op, not
// "admin not found". MySQL counts changed rows, so the old RowsAffected check turned the second of
// two owners writing a person's rights at once (both disable the row first) into a 500.
func TestAdminSetDisabledSameValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := *testCfg
	cfg.Automigrate = true
	s, err := NewForTest(ctx, cfg)
	require.NoError(t, err)
	defer s.Close()

	const user = "set-disabled-same-value"
	t.Cleanup(func() { _ = s.Admin().DeleteAdmin(context.Background(), user) })
	write := []entity.AdminPermission{{Section: "models", Access: entity.AccessWrite}}
	require.NoError(t, s.Admin().AddAccount(ctx, user, "unusable-hash", false, write))
	disabled := func() bool {
		t.Helper()
		acc, err := s.Admin().GetAccountWithPermissions(ctx, user)
		require.NoError(t, err)
		return acc.Disabled
	}

	// A missing account is still refused.
	require.EqualError(t, s.Admin().SetAccountDisabled(ctx, "no-such-admin-row", true), "admin not found")

	// Enabling an enabled row, disabling a disabled one: no error, state kept.
	require.False(t, disabled())
	require.NoError(t, s.Admin().SetAccountDisabled(ctx, user, false))
	require.False(t, disabled())
	require.NoError(t, s.Admin().SetAccountDisabled(ctx, user, true))
	require.NoError(t, s.Admin().SetAccountDisabled(ctx, user, true))
	require.True(t, disabled())

	// Concurrent writers of the same value all succeed (the access stage of two owners at once).
	for _, want := range []bool{false, true, false} {
		var wg sync.WaitGroup
		errs := make([]error, 6)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = s.Admin().SetAccountDisabled(ctx, user, want)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "writer %d of disabled=%v", i, want)
		}
		require.Equal(t, want, disabled())
	}
}
