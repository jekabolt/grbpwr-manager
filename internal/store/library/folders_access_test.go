package library_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestFolderAccessEpochModel(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	f := mustCreate(t, lib, j, 0, "share "+tag())

	a, err := lib.GetFolderAccess(ctx, f.Id)
	require.NoError(t, err)
	require.Equal(t, entity.LibraryFolderAccessTeam, a.Level)
	require.Nil(t, a.Link)

	a, err = lib.SetFolderAccess(ctx, f.Id, entity.LibraryFolderAccessLink, 0, "pasha")
	require.NoError(t, err)
	require.Equal(t, entity.LibraryFolderAccessLink, a.Level)
	require.NotNil(t, a.Link)
	first := a.Link.Epoch
	require.Equal(t, "pasha", a.Link.SharedBy)
	require.True(t, a.Link.SharedAt.Valid)
	require.False(t, a.Link.RevokedAt.Valid)

	// A TTL change on a live link keeps the link.
	a, err = lib.SetFolderAccess(ctx, f.Id, entity.LibraryFolderAccessLink, 24, "other")
	require.NoError(t, err)
	require.Equal(t, first, a.Link.Epoch)
	require.True(t, a.Link.ExpiresAt.Valid)
	require.Equal(t, "pasha", a.Link.SharedBy)

	// Rotate kills every token minted so far.
	row, err := lib.RotateFolderLink(ctx, f.Id)
	require.NoError(t, err)
	require.Equal(t, first+1, row.Epoch)

	// Back to team: revoked_at stamped; the public read sees the level.
	a, err = lib.SetFolderAccess(ctx, f.Id, entity.LibraryFolderAccessTeam, 0, "pasha")
	require.NoError(t, err)
	require.True(t, a.Link.RevokedAt.Valid)
	target, err := lib.GetFolderByPublicLink(ctx, f.Id)
	require.NoError(t, err)
	require.Equal(t, entity.LibraryFolderAccessTeam, target.AccessLevel)

	// Coming back to link reissues: a new epoch, revoked_at cleared.
	a, err = lib.SetFolderAccess(ctx, f.Id, entity.LibraryFolderAccessLink, 0, "pasha")
	require.NoError(t, err)
	require.Equal(t, first+2, a.Link.Epoch)
	require.False(t, a.Link.RevokedAt.Valid)

	got, err := lib.GetFolder(ctx, f.Id)
	require.NoError(t, err)
	require.Equal(t, entity.LibraryFolderAccessLink, got.AccessLevel)

	require.NoError(t, lib.RecordFolderPublicAccess(ctx, map[int]int64{f.Id: 3}, map[int]time.Time{f.Id: time.Now().UTC()}))
	a, err = lib.GetFolderAccess(ctx, f.Id)
	require.NoError(t, err)
	require.EqualValues(t, 3, a.Link.AccessCount)
	require.True(t, a.Link.LastAccessAt.Valid)

	_, err = lib.SetFolderAccess(ctx, 1<<30, entity.LibraryFolderAccessLink, 0, "pasha")
	require.ErrorIs(t, err, entity.ErrFolderNotFound)
	_, err = lib.GetFolderByPublicLink(ctx, 1<<30)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestFolderPublicItemsLiveSubtree(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	root := mustCreate(t, lib, j, 0, "pub "+tag())
	sub := mustCreate(t, lib, j, root.Id, "raw")
	other := mustCreate(t, lib, j, 0, "other "+tag())
	_, uploader := insertAdmin(t, raw)

	top, _ := insertFile(t, raw, "image/png", "team", uploader, root.Id)
	nested, _ := insertFile(t, raw, "image/png", "link", uploader, sub.Id)
	private, _ := insertFile(t, raw, "image/png", "people", uploader, root.Id)
	foreign, _ := insertFile(t, raw, "image/png", "team", uploader, other.Id)
	mirror, _ := insertFile(t, raw, "application/pdf", "team", uploader, root.Id)
	_, err := raw.Exec(`UPDATE library_file SET source = ?, source_url = 'https://x/p.pdf' WHERE id = ?`,
		entity.LibraryFileSourceTechCardPattern, mirror)
	require.NoError(t, err)
	photo := insertMedia(t, raw)
	require.NoError(t, lib.SetMediaFolder(ctx, photo, sub.Id))

	items, err := lib.ListFolderPublicItems(ctx, root.Id)
	require.NoError(t, err)
	seen := map[[2]int]string{}
	for _, it := range items {
		seen[[2]int{int(it.Source), it.Id}] = it.Path
	}
	require.Len(t, items, 3, "%+v", items)
	require.Equal(t, "", seen[[2]int{int(entity.LibrarySourceFile), top}])
	require.Equal(t, "raw", seen[[2]int{int(entity.LibrarySourceFile), nested}])
	require.Equal(t, "raw", seen[[2]int{int(entity.LibrarySourceMedia), photo}])
	require.Equal(t, "", items[0].Path, "root items first")

	// «download all» holds exactly the listed items (no people file, no mirror, nothing foreign).
	zipSnap, err := lib.GetFolderPublicZip(ctx, root.Id)
	require.NoError(t, err)
	zipped := map[[2]int]bool{}
	for _, o := range zipSnap.Objects {
		zipped[[2]int{int(o.Source), o.Id}] = true
		require.False(t, o.StoredURL)
	}
	require.Len(t, zipSnap.Objects, 3, "%+v", zipSnap.Objects)
	for k := range seen {
		require.True(t, zipped[k], "listed item %v must be in the zip", k)
	}
	require.Equal(t, root.Id, zipSnap.Root.Id)

	_, err = lib.GetFolderPublicFile(ctx, root.Id, nested)
	require.NoError(t, err)
	for _, id := range []int{private, foreign, mirror} {
		_, err = lib.GetFolderPublicFile(ctx, root.Id, id)
		require.ErrorIs(t, err, sql.ErrNoRows, "file %d must not open through the folder", id)
	}
	m, err := lib.GetFolderPublicMedia(ctx, root.Id, photo)
	require.NoError(t, err)
	require.NotEmpty(t, m.FileName)
	_, err = lib.GetFolderPublicMedia(ctx, other.Id, photo)
	require.ErrorIs(t, err, sql.ErrNoRows)

	// Moved out = gone, on the same link; moved in = there.
	_, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceFile, Id: nested}}, other.Id)
	require.NoError(t, err)
	_, err = lib.GetFolderPublicFile(ctx, root.Id, nested)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceFile, Id: foreign}}, sub.Id)
	require.NoError(t, err)
	_, err = lib.GetFolderPublicFile(ctx, root.Id, foreign)
	require.NoError(t, err)

	// The витрина lists the folder with its live count once it is shared.
	_, err = lib.SetFolderAccess(ctx, root.Id, entity.LibraryFolderAccessLink, 0, "pasha")
	require.NoError(t, err)
	shared, err := lib.ListSharedFolders(ctx)
	require.NoError(t, err)
	found := false
	for _, s := range shared {
		if s.Folder.Id == root.Id {
			found = true
			require.Equal(t, 3, s.FileCount)
		}
		require.NotEqual(t, other.Id, s.Folder.Id)
	}
	require.True(t, found)
}
