package cache

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/require"
)

// clockForTest makes the registry read a clock the test moves.
func clockForTest(t *testing.T) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	registry.mu.Lock()
	registry.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	registry.mu.Unlock()
	return func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
}

// A load whose hero or margin read failed (Partial) serves the defaults only until the retry window:
// the first read after it loads the team again and the real hero / margin show up. Inside the
// window nothing is read again (no load per request while the database is sick).
func TestPartialLoadIsRetried(t *testing.T) {
	resetForTest(t)
	SetStrict(true)
	advance := clockForTest(t)
	fl := newFakeLoader()
	partial := teamDict("bravo")
	partial.Hero = nil          // the hero read failed
	partial.TargetMarginPct = 0 // the margin read failed
	partial.Partial = true
	fl.data[2] = partial
	SetLoader(fl.load)
	b := teamCtx(2)

	def := entity.DefaultAlertThresholds().TargetMarginPct
	require.Equal(t, def, GetTargetMarginPct(b))
	require.Empty(t, GetHero(b).Entities)
	require.Equal(t, 1, fl.callsOf(2))

	full := teamDict("bravo")
	full.Hero = &entity.HeroFullWithTranslations{NavFeatured: entity.NavFeaturedWithTranslations{Men: entity.NavFeaturedEntityWithTranslations{FeaturedTag: "real-hero"}}}
	full.TargetMarginPct = 61
	fl.mu.Lock()
	fl.data[2] = full
	fl.mu.Unlock()

	advance(defaultPartialRetry / 2)
	require.Equal(t, def, GetTargetMarginPct(b), "inside the window the snapshot is served as is")
	require.Equal(t, 1, fl.callsOf(2))

	advance(defaultPartialRetry)
	require.Equal(t, 61.0, GetTargetMarginPct(b), "after the window the team is read again")
	require.Equal(t, "real-hero", GetHero(b).NavFeatured.Men.FeaturedTag)
	require.Equal(t, 2, fl.callsOf(2))

	advance(10 * defaultPartialRetry)
	require.Equal(t, 61.0, GetTargetMarginPct(b))
	require.Equal(t, 2, fl.callsOf(2), "a complete snapshot is not reloaded")
}

// A retry that fails outright keeps the snapshot it had (the dictionary stays served) and tries
// again after another window.
func TestPartialRetryFailureKeepsSnapshot(t *testing.T) {
	resetForTest(t)
	SetStrict(true)
	advance := clockForTest(t)
	fl := newFakeLoader()
	partial := teamDict("bravo")
	partial.TargetMarginPct = 0
	partial.Partial = true
	fl.data[2] = partial
	SetLoader(fl.load)
	b := teamCtx(2)
	require.Equal(t, "bravo", GetCategories(b)[0].Name[:5])

	fl.mu.Lock()
	fl.err[2] = errors.New("db down")
	fl.mu.Unlock()
	advance(defaultPartialRetry + time.Second)
	require.Len(t, GetCategories(b), 1, "the failed retry keeps the snapshot")
	require.Equal(t, 2, fl.callsOf(2))
	require.Len(t, GetCategories(b), 1)
	require.Equal(t, 2, fl.callsOf(2), "the failed retry pushed the next one a window away")

	fl.mu.Lock()
	delete(fl.err, 2)
	full := teamDict("bravo")
	full.TargetMarginPct = 55
	fl.data[2] = full
	fl.mu.Unlock()
	advance(defaultPartialRetry + time.Second)
	require.Equal(t, 55.0, GetTargetMarginPct(b))
	require.Equal(t, 3, fl.callsOf(2))
}

// Team #1 at boot: the margin read in app.go failed → MarkPartial → the first read after the window
// loads team #1 through the loader and the stored margin replaces the default.
func TestMarkPartialTeamOne(t *testing.T) {
	resetForTest(t)
	advance := clockForTest(t)
	one := teamDict("alpha")
	one.TargetMarginPct = 0
	one.Dict.OrderStatuses = allOrderStatuses()
	require.NoError(t, InitConsts(teamCtx(tenant.TeamOneID), one.Dict, &entity.HeroFullWithTranslations{}))
	fl := newFakeLoader()
	stored := teamDict("alpha")
	stored.TargetMarginPct = 47
	fl.data[tenant.TeamOneID] = stored
	SetLoader(fl.load)
	ctx := teamCtx(tenant.TeamOneID)

	def := entity.DefaultAlertThresholds().TargetMarginPct
	require.Equal(t, def, GetTargetMarginPct(ctx))
	advance(time.Hour)
	require.Equal(t, def, GetTargetMarginPct(ctx), "without MarkPartial a complete snapshot is kept")
	require.Equal(t, 0, fl.callsOf(tenant.TeamOneID))

	MarkPartial(ctx)
	require.Equal(t, def, GetTargetMarginPct(ctx))
	advance(defaultPartialRetry)
	require.Equal(t, 47.0, GetTargetMarginPct(ctx))
	require.Equal(t, 1, fl.callsOf(tenant.TeamOneID))
}

// A partial retry that read the old values must not overwrite an admin update committed while it
// ran: the setter's value stays and the snapshot is loaded again after the window.
func TestPartialRetryKeepsConcurrentUpdate(t *testing.T) {
	resetForTest(t)
	SetStrict(true)
	advance := clockForTest(t)
	fl := newFakeLoader()
	partial := teamDict("bravo")
	partial.TargetMarginPct = 0
	partial.Partial = true
	fl.data[2] = partial
	SetLoader(fl.load)
	b := teamCtx(2)
	require.Equal(t, entity.DefaultAlertThresholds().TargetMarginPct, GetTargetMarginPct(b))

	stale := teamDict("bravo")
	stale.TargetMarginPct = 40 // what the retry read before the update
	fl.mu.Lock()
	fl.data[2] = stale
	fl.gate = make(chan struct{})
	fl.mu.Unlock()
	advance(defaultPartialRetry + time.Second)

	done := make(chan struct{})
	go func() { defer close(done); _ = GetTargetMarginPct(b) }()
	require.Eventually(t, func() bool {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		_, ok := registry.inflight[2]
		return ok
	}, 2*time.Second, time.Millisecond)

	SetTargetMarginPct(b, 70)
	close(fl.gate)
	<-done
	require.Equal(t, 70.0, GetTargetMarginPct(b), "the slower retry must not overwrite the update")

	fl.mu.Lock()
	fl.gate = nil
	fresh := teamDict("bravo")
	fresh.TargetMarginPct = 70
	fl.data[2] = fresh
	fl.mu.Unlock()
	advance(defaultPartialRetry + time.Second)
	require.Equal(t, 70.0, GetTargetMarginPct(b))
	require.Equal(t, 3, fl.callsOf(2), "the dropped retry is tried again after the window")
}
