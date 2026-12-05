package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ReplaceMediaPicture (a rotated photo): the picture columns move, everything that says where the
// row lives and what it is called stays, and a library file twinned to the photo by its OLD content
// hash stays hidden behind it — one tile before the turn, one tile after.
func TestReplaceMediaPictureKeepsTheRowAndItsTwin(t *testing.T) {
	filesGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ctx = superCtx(ctx)

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)
	lib := s.Library()
	both := entity.LibraryBranches{Media: true, Files: true}

	b := make([]byte, 32)
	_, err = rand.Read(b)
	require.NoError(t, err)
	oldHash := hex.EncodeToString(b)

	folder := insertLibFolderFixture(ctx, t, 0, "test-media-replace")
	adminID, admin := insertAdminFixture(ctx, t, "test-media-replace-admin")
	t0 := time.Date(2033, 2, 3, 12, 0, 0, 0, time.UTC)

	twinFile := libFixture{name: "turn.png", ct: "image/png", size: 100, created: t0, folder: folder, kind: entity.FileKindOf("image/png")}
	insertLibFileFixture(ctx, t, &twinFile, adminID, admin)
	_, err = testDB.ExecContext(ctx, `UPDATE library_file SET sha256 = ? WHERE id = ?`, oldHash, twinFile.id)
	require.NoError(t, err)

	photo := libFixture{name: "turn.png", kind: entity.LibraryKindImage, w: 1080, h: 1350, size: 90, created: t0.Add(time.Minute), folder: folder}
	insertLibMediaFixture(ctx, t, &photo)
	_, err = testDB.ExecContext(ctx, `UPDATE media SET content_hash = ?, lib_color = 'red' WHERE id = ?`, oldHash, photo.id)
	require.NoError(t, err)

	before, err := s.Media().GetMediaById(ctx, photo.id)
	require.NoError(t, err)
	require.False(t, before.SourceSha256.Valid, "fixture: twin by content hash only")

	listed := func() []string {
		rows, _, err := lib.ListItems(ctx, both, entity.LibraryItemFilter{FolderId: folder}, entity.LibrarySortNew, 50, 0)
		require.NoError(t, err)
		return rowKeys(rows)
	}
	oneTile := listed()
	require.Len(t, oneTile, 1)

	err = s.Media().ReplaceMediaPicture(ctx, photo.id, &entity.MediaItem{
		FullSizeMediaURL: "https://cdn/turned-og.webp", FullSizeWidth: 1350, FullSizeHeight: 1080,
		CompressedMediaURL: "https://cdn/turned-c.webp", CompressedWidth: 1350, CompressedHeight: 1080,
		ThumbnailMediaURL: "https://cdn/turned-t.webp", ThumbnailWidth: 1350, ThumbnailHeight: 1080,
		BlurHash:     sql.NullString{String: "LKO2?U%2Tw=w", Valid: true},
		PixelPreview: sql.NullString{String: "data:image/png;base64,AA", Valid: true},
		ContentHash:  sql.NullString{String: "ABCDEF", Valid: true},
	})
	require.NoError(t, err)

	after, err := s.Media().GetMediaById(ctx, photo.id)
	require.NoError(t, err)
	assert.Equal(t, "https://cdn/turned-og.webp", after.FullSizeMediaURL)
	assert.Equal(t, "https://cdn/turned-t.webp", after.ThumbnailMediaURL)
	assert.Equal(t, 1350, after.ThumbnailWidth)
	assert.Equal(t, 1080, after.ThumbnailHeight)
	assert.Equal(t, "abcdef", after.ContentHash.String, "normalized like an insert")
	assert.Equal(t, "LKO2?U%2Tw=w", after.BlurHash.String)
	// What stays.
	assert.True(t, before.CreatedAt.Equal(after.CreatedAt))
	assert.Equal(t, before.FileName, after.FileName)
	assert.Equal(t, before.FolderId, after.FolderId)
	assert.Equal(t, "red", after.Color.String)
	// The old hash is pinned as the source, so the twin file stays behind the photo.
	assert.Equal(t, oldHash, after.SourceSha256.String)
	assert.Equal(t, oneTile, listed())

	// A second turn keeps the first source sha (COALESCE never overwrites).
	require.NoError(t, s.Media().ReplaceMediaPicture(ctx, photo.id, &entity.MediaItem{
		FullSizeMediaURL: "https://cdn/again-og.webp", CompressedMediaURL: "https://cdn/again-c.webp",
		ThumbnailMediaURL: "https://cdn/again-t.webp", ContentHash: sql.NullString{String: "123456", Valid: true},
	}))
	again, err := s.Media().GetMediaById(ctx, photo.id)
	require.NoError(t, err)
	assert.Equal(t, oldHash, again.SourceSha256.String)
	assert.Equal(t, oneTile, listed())

	err = s.Media().ReplaceMediaPicture(ctx, 2_000_000_000, &entity.MediaItem{FullSizeMediaURL: "x"})
	require.ErrorIs(t, err, entity.ErrMediaNotFound)
}
