package admin

import (
	"context"
	"sync"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/cache"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// dataRevalidator records every revalidation request it is asked for.
type dataRevalidator struct {
	mu   sync.Mutex
	data []dto.RevalidationData
}

func (r *dataRevalidator) RevalidateAll(_ context.Context, d *dto.RevalidationData) error {
	r.mu.Lock()
	r.data = append(r.data, *d)
	r.mu.Unlock()
	return nil
}

func (r *dataRevalidator) got() []dto.RevalidationData {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]dto.RevalidationData(nil), r.data...)
}

func renameRig(t *testing.T, group entity.UsedValueGroup, res entity.UsedValueRenameResult) (*Server, *mocks.MockRepository, *dataRevalidator) {
	t.Helper()
	repo := mocks.NewMockRepository(t)
	dict := mocks.NewMockDictionary(t)
	repo.EXPECT().Dictionary().Return(dict)
	dict.EXPECT().RenameUsedValue(mock.Anything, group, "zorblue", "midnight", mock.Anything).Return(res, nil)
	re := &dataRevalidator{}
	return &Server{repo: repo, re: re, revalidateSem: make(chan struct{}, 1), revalCtx: context.Background()}, repo, re
}

// A colourway colour rename redraws the renamed colourways the way a colourway update does: hero
// and dictionary refreshed, one revalidation naming every renamed colourway.
func TestRenameUsedValueColourwayRevalidatesRenamedColourways(t *testing.T) {
	t.Cleanup(func() { cache.RefreshDictionary(context.Background(), &entity.DictionaryInfo{}) })
	s, repo, re := renameRig(t, entity.UsedValueGroupColorwayColour,
		entity.UsedValueRenameResult{Changed: 3, Skipped: 1, ColorwayIDs: []int{4, 9}})
	hero := mocks.NewMockHero(t)
	dc := mocks.NewMockCache(t)
	repo.EXPECT().Hero().Return(hero)
	repo.EXPECT().Cache().Return(dc)
	hero.EXPECT().RefreshHero(mock.Anything).Return(nil).Once()
	dc.EXPECT().GetDictionaryInfo(mock.Anything).Return(&entity.DictionaryInfo{}, nil).Once()

	resp, err := s.RenameUsedValue(context.Background(), &pb_admin.RenameUsedValueRequest{
		Group: pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR, From: "zorblue", To: "midnight",
	})
	require.NoError(t, err)
	require.Equal(t, int32(3), resp.GetChanged())
	s.revalWG.Wait()
	require.Equal(t, []dto.RevalidationData{{Products: []int{4, 9}, Hero: true}}, re.got())
}

// A material rename and a rename that changed nothing send nothing and refresh nothing (the mock
// repository has no Hero/Cache expectations, so any refresh fails the test).
func TestRenameUsedValueNoRevalidation(t *testing.T) {
	for _, c := range []struct {
		name  string
		group entity.UsedValueGroup
		pb    pb_admin.UsedValueGroup
		res   entity.UsedValueRenameResult
	}{
		{"material", entity.UsedValueGroupMaterialColour, pb_admin.UsedValueGroup_USED_VALUE_GROUP_MATERIAL_COLOUR,
			entity.UsedValueRenameResult{Changed: 2}},
		{"zero change", entity.UsedValueGroupColorwayColour, pb_admin.UsedValueGroup_USED_VALUE_GROUP_COLORWAY_COLOUR,
			entity.UsedValueRenameResult{Skipped: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, re := renameRig(t, c.group, c.res)
			_, err := s.RenameUsedValue(context.Background(), &pb_admin.RenameUsedValueRequest{Group: c.pb, From: "zorblue", To: "midnight"})
			require.NoError(t, err)
			s.revalWG.Wait()
			require.Empty(t, re.got())
		})
	}
}
