package auth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestAdminCachesSweepExpiredEntries — account states past their stale window and admin ids past
// their TTL are dropped on the next write once a sweep is due; fresh entries stay.
//
// MUTATION: sweepAdminCachesLocked returns at once → red (the dead entries stay).
func TestAdminCachesSweepExpiredEntries(t *testing.T) {
	h := newActorHarness(t)
	srv := h.srv
	past := h.now.Add(-time.Minute)
	for _, u := range []string{"gone1", "gone2"} {
		srv.adminStates[u] = adminAccountStateEntry{exists: true, expires: past, staleUntil: past}
		srv.adminIDs.Store(u, adminIDEntry{expires: past})
	}
	srv.adminIDs.Store("alice", adminIDEntry{expires: h.now.Add(time.Hour)})

	h.now = h.now.Add(2 * time.Minute)
	require.True(t, srv.storeAdminAccountState("dave", "dave", 0, adminAccountStateEntry{
		exists: true, expires: h.now.Add(time.Hour), staleUntil: h.now.Add(time.Hour),
	}))

	for _, u := range []string{"gone1", "gone2"} {
		_, ok := srv.adminStates[u]
		require.False(t, ok, "expired account state %s must be swept", u)
		_, ok = srv.adminIDs.Load(u)
		require.False(t, ok, "expired admin id %s must be swept", u)
	}
	for _, u := range []string{"alice", "bob", "carol", "dave"} {
		_, ok := srv.adminStates[u]
		require.True(t, ok, "fresh account state %s stays", u)
	}
	_, ok := srv.adminIDs.Load("alice")
	require.True(t, ok, "fresh admin id stays")
}
