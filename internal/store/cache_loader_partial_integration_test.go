package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A failed read of the house margin target does not fail the team load (the dictionary is served)
// but marks the data Partial, so the cache reads the team again after its retry window instead of
// keeping the built-in default until the snapshot is dropped (L13 item 4). The table is renamed away
// for the read: the failure is a real SQL error, not a mock.
func TestLoadTeamCacheMarksFailedMarginPartial(t *testing.T) {
	filesGuard(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	full, err := s.LoadTeamCache(ctx)
	require.NoError(t, err)
	require.False(t, full.Partial, "every read went through")
	require.NotNil(t, full.Hero)

	_, err = s.DB().ExecContext(ctx, "RENAME TABLE `alert_setting` TO `alert_setting_l13_gone`")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = s.DB().ExecContext(context.Background(), "RENAME TABLE `alert_setting_l13_gone` TO `alert_setting`")
	})

	got, err := s.LoadTeamCache(ctx)
	require.NoError(t, err, "a best-effort read never fails the load")
	require.NotNil(t, got.Dict)
	require.True(t, got.Partial, "a failed margin read must not be kept as the team's data")
	require.Zero(t, got.TargetMarginPct)
}
