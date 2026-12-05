package admin

import (
	"context"
	"sync"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/require"
)

// recordingRevalidator records the team of every revalidation it is asked for.
type recordingRevalidator struct {
	mu    sync.Mutex
	teams []int64
}

func (r *recordingRevalidator) RevalidateAll(ctx context.Context, _ *dto.RevalidationData) error {
	t, _ := tenant.From(ctx)
	r.mu.Lock()
	r.teams = append(r.teams, t.ID)
	r.mu.Unlock()
	return nil
}

func (r *recordingRevalidator) got() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.teams...)
}

// TestRevalidateOnlyTheChangedTeamsShop: in teams mode an admin change redraws only the shop of the
// team that made it. The storefront team's change goes to the storefront (the raw revalidator);
// any other team's change goes to the shop router under that team, never to the storefront; a
// no-shop installation never touches the storefront; a ctx with no team redraws nothing.
func TestRevalidateOnlyTheChangedTeamsShop(t *testing.T) {
	storefront := tenant.Team{ID: tenant.TeamOneID, Slug: "grbpwr"}
	other := tenant.Team{ID: 2, Slug: "x7"}

	cases := []struct {
		name           string
		cfg            platformstore.Config
		ctx            context.Context
		wantStorefront []int64
		wantShops      []int64
	}{
		{"storefront team", platformstore.Config{StorefrontTeamID: 1}, tenant.With(context.Background(), storefront), []int64{1}, nil},
		{"other team", platformstore.Config{StorefrontTeamID: 1}, tenant.With(context.Background(), other), nil, []int64{2}},
		{"default storefront, other team", platformstore.Config{}, tenant.With(context.Background(), other), nil, []int64{2}},
		{"no team", platformstore.Config{StorefrontTeamID: 1}, context.Background(), nil, nil},
		{"no shop, team one", platformstore.Config{DSN: "x", StorefrontNone: true}, tenant.With(context.Background(), storefront), nil, []int64{1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, shops := &recordingRevalidator{}, &recordingRevalidator{}
			s := &Server{
				re:            base,
				platform:      platformHandle{store: &platformstore.Store{}, cfg: tc.cfg},
				shopW:         &ShopWiring{Revalidator: shops},
				revalidateSem: make(chan struct{}, 1),
				revalCtx:      context.Background(),
			}
			s.revalidateAsync(tc.ctx, &dto.RevalidationData{Hero: true})
			s.revalWG.Wait()
			require.Equal(t, tc.wantStorefront, base.got(), "storefront revalidations")
			require.Equal(t, tc.wantShops, shops.got(), "shop revalidations")
		})
	}
}
