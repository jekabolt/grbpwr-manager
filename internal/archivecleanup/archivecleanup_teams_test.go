package archivecleanup

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// teamFiles / teamCards record which team's context each half of the tick ran under.
type teamFiles struct {
	*fakeFiles
	mu    sync.Mutex
	teams []int64
}

func (f *teamFiles) ListObjectsOlderThan(ctx context.Context, segment string, cutoff time.Time) ([]string, error) {
	if team, ok := tenant.From(ctx); ok {
		f.mu.Lock()
		f.teams = append(f.teams, team.ID)
		f.mu.Unlock()
	}
	return f.fakeFiles.ListObjectsOlderThan(ctx, segment, cutoff)
}

type teamCards struct {
	*fakeTechCards
	mu    sync.Mutex
	teams []int64
}

func (c *teamCards) ExpireStaleTechCardImports(ctx context.Context, olderThan time.Time) (int64, error) {
	if team, ok := tenant.From(ctx); ok {
		c.mu.Lock()
		c.teams = append(c.teams, team.ID)
		c.mu.Unlock()
	}
	return c.fakeTechCards.ExpireStaleTechCardImports(ctx, olderThan)
}

type teamRepo struct {
	dependency.Repository
	cards *teamCards
}

func (r *teamRepo) TechCards() dependency.TechCards { return r.cards }

// TestTickVisitsEveryTeam — with a team loop, one tick runs both halves (bucket listing and the
// stale-import UPDATE) under every team's own context, so each team's prefix and database are
// cleaned, not only team #1's.
//
// MUTATION: runTick ignores w.teams (runCleanup on the bare ctx) → red.
func TestTickVisitsEveryTeam(t *testing.T) {
	_, ff := newFixture(nil, nil)
	files := &teamFiles{fakeFiles: ff}
	repo := &teamRepo{cards: &teamCards{fakeTechCards: &fakeTechCards{}}}
	w := New(nil, repo, files)
	w.SetTeamLoop(func(ctx context.Context, tick func(context.Context) bool) bool {
		ok := true
		for _, id := range []int64{1, 2, 3} {
			if !tick(tenant.With(ctx, tenant.Team{ID: id})) {
				ok = false
			}
		}
		return ok
	})
	if !w.runTick(context.Background()) {
		t.Fatal("tick failed")
	}

	listed := uniq(files.teams)
	if want := []int64{1, 2, 3}; !equalInts(listed, want) || len(files.teams) != len(want)*len(cleanableSegments) {
		t.Fatalf("bucket listing teams: %v", files.teams)
	}
	if want := []int64{1, 2, 3}; !equalInts(repo.cards.teams, want) {
		t.Fatalf("import expiry teams: %v", repo.cards.teams)
	}
}

func uniq(in []int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func equalInts(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
