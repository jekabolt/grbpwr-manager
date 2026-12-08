package admin

import (
	"testing"
	"time"
)

// TestDesignBoardLastSyncSweep — an old lastSync entry of a card not syncing is forgotten (its next
// band read kicks a sync either way); a running card's and a recent one stay.
//
// MUTATION: sweepLocked returns at once → red.
func TestDesignBoardLastSyncSweep(t *testing.T) {
	now := time.Now()
	old := now.Add(-2 * designBoardResyncEvery)
	l := &designBoardLabeller{
		running:  map[string]bool{"t2:7": true},
		again:    map[string]bool{},
		lastSync: map[string]time.Time{"t2:5": old, "t2:7": old, "t3:5": now.Add(-time.Minute)},
	}
	l.sweepLocked(now)
	if _, ok := l.lastSync["t2:5"]; ok {
		t.Fatal("an old idle entry must be swept")
	}
	for _, k := range []string{"t2:7", "t3:5"} {
		if _, ok := l.lastSync[k]; !ok {
			t.Fatalf("%s must stay", k)
		}
	}
}
