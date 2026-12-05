package admin

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ReplaceMediaPicture: pure handler tests on the strict mocks of content_delete_test.go. A call the
// test did not EXPECT fails it, so «the bucket is not touched» needs no assertion of its own.

const replacePayload = "data:image/png;base64,iVBORw0KGgo="

func imageRow(id int, kind string) *entity.MediaFull {
	row := delMediaRow(id)
	row.Kind = kind
	return row
}

func TestReplaceMediaPictureRewritesTheSameIdAndRefreshesHero(t *testing.T) {
	f := newDelFixture(t)
	f.media.EXPECT().GetMediaById(mock.Anything, 42).Return(imageRow(42, "image"), nil).Once()
	f.fs.EXPECT().GetBaseFolder().Return("base").Once()
	f.fs.EXPECT().ReplaceContentImage(mock.Anything, 42, replacePayload, "base", mock.Anything).
		Return(&pb_common.MediaFull{Id: 42}, nil).Once()
	f.hero.EXPECT().RefreshHero(mock.Anything).Return(nil).Once()
	turned := imageRow(42, "image")
	turned.FullSizeMediaURL = "https://cdn/new-og.webp"
	f.media.EXPECT().GetMediaById(mock.Anything, 42).Return(turned, nil).Once()

	resp, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 42, RawB64Image: replacePayload})
	require.NoError(t, err)
	require.EqualValues(t, 42, resp.GetMedia().GetId())
	require.Equal(t, "https://cdn/new-og.webp", resp.GetMedia().GetMedia().GetFullSize().GetMediaUrl())
}

func TestReplaceMediaPictureRefusals(t *testing.T) {
	t.Run("bad id", func(t *testing.T) {
		f := newDelFixture(t)
		_, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 0, RawB64Image: replacePayload})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
	t.Run("empty payload", func(t *testing.T) {
		f := newDelFixture(t)
		_, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 3})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
	t.Run("unknown id, another team's included", func(t *testing.T) {
		f := newDelFixture(t)
		f.media.EXPECT().GetMediaById(mock.Anything, 9).Return(nil, fmt.Errorf("failed to get media: %w", sql.ErrNoRows)).Once()
		_, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 9, RawB64Image: replacePayload})
		require.Equal(t, codes.NotFound, status.Code(err))
	})
	t.Run("row gone between the read and the write", func(t *testing.T) {
		f := newDelFixture(t)
		f.media.EXPECT().GetMediaById(mock.Anything, 9).Return(imageRow(9, "image"), nil).Once()
		f.fs.EXPECT().GetBaseFolder().Return("base").Once()
		f.fs.EXPECT().ReplaceContentImage(mock.Anything, 9, replacePayload, "base", mock.Anything).
			Return(nil, fmt.Errorf("failed to add media to db: %w", entity.ErrMediaNotFound)).Once()
		_, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 9, RawB64Image: replacePayload})
		require.Equal(t, codes.NotFound, status.Code(err))
	})
	for _, kind := range []string{"video", "vector", "model"} {
		t.Run(kind, func(t *testing.T) {
			f := newDelFixture(t)
			f.media.EXPECT().GetMediaById(mock.Anything, 5).Return(imageRow(5, kind), nil).Once()
			_, err := f.s.ReplaceMediaPicture(t.Context(), &pb_admin.ReplaceMediaPictureRequest{MediaId: 5, RawB64Image: replacePayload})
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
		})
	}
}
