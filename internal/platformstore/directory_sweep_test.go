package platformstore

import (
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// The team catalog cache forgets teams past its TTL (L13 item 3): a deleted team, or a retired slug
// nobody asks for again, is swept by the next write instead of staying in both maps for good.
func TestDirectoryCacheSweepsExpiredTeams(t *testing.T) {
	d := newDirectory(nil)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	for id := int64(2); id < 40; id++ {
		d.remember("slug-"+string(rune('a'+id)), tenant.Team{ID: id, Slug: "s"})
	}
	if len(d.byID) != 38 || len(d.bySlug) != 38 {
		t.Fatalf("setup: %d by id, %d by slug", len(d.byID), len(d.bySlug))
	}

	now = now.Add(2 * time.Minute)
	d.remember("fresh", tenant.Team{ID: 99, Slug: "fresh"})
	if len(d.byID) != 1 || len(d.bySlug) != 1 {
		t.Fatalf("after the sweep: %d by id, %d by slug; want only the fresh team", len(d.byID), len(d.bySlug))
	}
	if _, ok := d.cached(d.byID, 99); !ok {
		t.Fatal("the fresh team is not cached")
	}
}
