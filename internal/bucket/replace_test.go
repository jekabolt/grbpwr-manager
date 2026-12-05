package bucket

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// ReplaceContentImage runs the upload pipeline but writes the target row, never a new one: the
// strict mock fails the test if AddMedia is called.
func TestReplaceContentImageWritesTheTargetRowNotANewOne(t *testing.T) {
	ctx := context.Background()
	b, store, ms := newProbeBucket(t)
	png := makePNG(t, 30, 20)

	var row *entity.MediaItem
	ms.EXPECT().ReplaceMediaPicture(mock.Anything, 42, mock.Anything).
		RunAndReturn(func(_ context.Context, _ int, m *entity.MediaItem) error {
			row = m
			return nil
		}).Once()

	m, err := b.ReplaceContentImage(ctx, 42, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png), "probe", "turned")
	require.NoError(t, err)
	require.EqualValues(t, 42, m.GetId())
	require.NotNil(t, row)
	require.Equal(t, 30, row.FullSizeWidth)
	require.Equal(t, 20, row.FullSizeHeight)
	require.Equal(t, sha256Hex(store.storedUnder(t, "turned-og")), row.ContentHash.String)
	require.True(t, row.BlurHash.Valid)
}

// A row that vanished: the new objects are taken back, and the error still says not found.
func TestReplaceContentImageMissingRowRemovesTheNewObjects(t *testing.T) {
	ctx := context.Background()
	b, store, ms := newProbeBucket(t)
	png := makePNG(t, 16, 16)
	ms.EXPECT().ReplaceMediaPicture(mock.Anything, 9, mock.Anything).Return(entity.ErrMediaNotFound).Once()

	_, err := b.ReplaceContentImage(ctx, 9, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png), "probe", "gone")
	require.ErrorIs(t, err, entity.ErrMediaNotFound)
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.objects, fmt.Sprintf("objects left behind after %d puts", store.puts))
	require.Positive(t, store.puts)
}

func TestReplaceContentImageRefusesBadID(t *testing.T) {
	b, _, _ := newProbeBucket(t)
	_, err := b.ReplaceContentImage(context.Background(), 0, "data:image/png;base64,AA==", "probe", "x")
	require.Error(t, err)
}
