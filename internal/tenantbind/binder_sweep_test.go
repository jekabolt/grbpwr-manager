package tenantbind

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// The per-team and per-user caches forget keys nobody asks for again (L13 item 3): once their TTL
// has passed, the next write to any cache sweeps them, instead of the map growing with every team
// and every user the process has ever seen.
func TestBinderCachesSweepExpiredEntries(t *testing.T) {
	b, p := teamsBinder(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }

	for id := int64(100); id < 150; id++ {
		p.operators[id] = true
		if _, err := b.Operator(ctx, id); err != nil {
			t.Fatal(err)
		}
		team := tenant.Team{ID: id, Slug: "t", DBName: "lkb_t_x", Profile: tenant.ProfileStandard, Status: tenant.StatusActive}
		if _, err := b.Features(ctx, team); err != nil {
			t.Fatal(err)
		}
		if _, err := b.SessionActive(ctx, "sid-"+string(rune('a'+id-100))); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.operators) != 50 || len(b.features) != 50 {
		t.Fatalf("setup: %d operators, %d features cached", len(b.operators), len(b.features))
	}

	// Past every TTL and the sweep interval: one more lookup sweeps everything that expired.
	now = now.Add(2 * time.Minute)
	if _, err := b.Operator(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if got := len(b.operators); got != 1 {
		t.Fatalf("operators after sweep: %d entries, want 1 (the fresh one)", got)
	}
	if got := len(b.features); got != 0 {
		t.Fatalf("features after sweep: %d entries, want 0", got)
	}
	if got := len(b.sessions); got != 0 {
		t.Fatalf("sessions after sweep: %d entries, want 0", got)
	}
}

// A fresh entry survives a sweep: the sweep only drops what the read would treat as a miss anyway.
func TestBinderSweepKeepsFreshEntries(t *testing.T) {
	b, p := teamsBinder(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	if _, err := b.Features(ctx, acme); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := b.Operator(ctx, 42); err != nil { // a write, but no sweep due yet and acme is fresh
		t.Fatal(err)
	}
	calls := p.calls
	if _, err := b.Features(ctx, acme); err != nil {
		t.Fatal(err)
	}
	if p.calls != calls {
		t.Fatal("a fresh feature entry was dropped")
	}
}
