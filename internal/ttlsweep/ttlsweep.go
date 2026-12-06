// Package ttlsweep keeps in-memory caches keyed by team, user or host from growing without bound.
//
// A cache that only checks an entry's expiry when the same key is read again never forgets a key
// that is not asked for again (a deleted team, a user who left, a one-off host): its map grows with
// the number of teams and users the process has ever seen. Every such cache sweeps its expired
// entries at most once per Every (Clock.Due) and is capped (Sweep's max): past the cap whatever is
// left is dropped at once, which is a burst of misses, never a wrong answer.
//
// The caller holds its own lock around both calls; nothing here is safe for concurrent use.
package ttlsweep

import "time"

// DefaultEvery is how often a cache below its cap sweeps.
const DefaultEvery = time.Minute

// Clock decides when a sweep is due. The zero value sweeps on its first call, then every DefaultEvery.
type Clock struct {
	Every time.Duration
	last  time.Time
}

// Due reports whether a sweep is due at now (and records it as done): the interval has passed since
// the last sweep, or the map already holds max entries (max <= 0: no cap).
func (c *Clock) Due(now time.Time, size, max int) bool {
	every := c.Every
	if every <= 0 {
		every = DefaultEvery
	}
	if (max > 0 && size >= max) || c.last.IsZero() || now.Sub(c.last) >= every {
		c.last = now
		return true
	}
	return false
}

// Sweep deletes the entries of m that dead reports, then, when m still holds max entries or more
// (max > 0), returns a new empty map. It returns m itself otherwise.
func Sweep[K comparable, V any](m map[K]V, dead func(V) bool, max int) map[K]V {
	for k, v := range m {
		if dead(v) {
			delete(m, k)
		}
	}
	if max > 0 && len(m) >= max {
		return make(map[K]V)
	}
	return m
}
