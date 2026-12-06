package ttlsweep

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClockDue(t *testing.T) {
	var c Clock
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	require.True(t, c.Due(t0, 0, 10), "the first call sweeps")
	require.False(t, c.Due(t0.Add(time.Second), 1, 10))
	require.True(t, c.Due(t0.Add(time.Second), 10, 10), "a full map sweeps at once")
	require.False(t, c.Due(t0.Add(2*time.Second), 3, 10))
	require.True(t, c.Due(t0.Add(time.Second+DefaultEvery), 3, 10), "then every interval")
}

func TestSweep(t *testing.T) {
	m := map[int]int{1: 1, 2: 2, 3: 3, 4: 4}
	m = Sweep(m, func(v int) bool { return v%2 == 0 }, 0)
	require.Equal(t, map[int]int{1: 1, 3: 3}, m)
	m = Sweep(m, func(int) bool { return false }, 2)
	require.Empty(t, m, "still at the cap after the sweep: dropped")
}
