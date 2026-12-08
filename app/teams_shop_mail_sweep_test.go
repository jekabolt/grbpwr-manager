package app

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestShopIdentitiesSweepExpired — identities of teams not asked for again are dropped once
// expired, so the cache does not grow with every team the process has seen.
//
// MUTATION: drop the sweep in resolve → red.
func TestShopIdentitiesSweepExpired(t *testing.T) {
	p := &fakeShopPlatform{shops: map[int64]platformstore.TeamShop{}}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	s := newShopIdentities(p)
	s.now = func() time.Time { return now }
	for id := int64(2); id <= 6; id++ {
		if _, err := s.resolve(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.resolve(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if len(s.teams) != 1 {
		t.Fatalf("expired identities should be swept, %d left", len(s.teams))
	}
	if _, ok := s.teams[7]; !ok {
		t.Fatal("the fresh identity stays")
	}
}
