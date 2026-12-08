package mail

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// TestShopTeamShareOfTheBudget — a shop that used its own share waits; another shop still sends.
//
// MUTATION: lane() takes s.acquire instead of s.teamAcquire(teamID) → red (team 5 sends again).
func TestShopTeamShareOfTheBudget(t *testing.T) {
	f := newShopFixture(t, 0)
	f.s.teamRate = rate.Limit(0.0001) // one token, then practically none
	team5 := f.s.lane(5, time.Now()).acquire
	team6 := f.s.lane(6, time.Now()).acquire

	require.NoError(t, team5(context.Background()), "the first letter goes")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := team5(ctx)
	require.Error(t, err, "team 5 used its share")
	require.NoError(t, team6(context.Background()), "team 6 has its own share")
}

// TestShopPruneTeams — per-team state that no longer changes anything is dropped; live state stays.
//
// MUTATION: pruneTeams returns at once → red.
func TestShopPruneTeams(t *testing.T) {
	f := newShopFixture(t, 0)
	s := f.s
	now := time.Now()
	old := now.Add(-time.Hour)
	s.holds[1] = shopHold{failures: 3, until: old}
	s.holds[2] = shopHold{failures: 1, until: now.Add(time.Minute)}
	s.cools[1] = old
	s.cools[2] = now.Add(time.Minute)
	s.owed[1] = false
	s.owed[2] = true
	s.swept[1] = old
	s.swept[2] = now
	s.teamSends(1, old)
	s.teamSends(2, now)

	s.pruneTeams(now)

	for name, n := range map[string]int{"holds": len(s.holds), "cools": len(s.cools), "owed": len(s.owed),
		"swept": len(s.swept), "sends": len(s.sends)} {
		require.Equal(t, 1, n, name)
	}
	require.Contains(t, s.holds, int64(2))
	require.Contains(t, s.cools, int64(2))
	require.Contains(t, s.owed, int64(2))
	require.Contains(t, s.swept, int64(2))
	require.Contains(t, s.sends, int64(2))
}
