package library_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/libraryzip"
	"github.com/jekabolt/grbpwr-manager/internal/store"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard/pkgdb"
	"github.com/stretchr/testify/require"
)

// Folder DB tests run only against the disposable container of ~/.claude/scripts/test-db.sh (CI=1,
// MYSQL_*), like the design band probes. Names carry a per-test random tag: the folder table is shared
// by every test in the run, root siblings included.

var (
	dbOnce sync.Once
	dbRep  dependency.Repository
	dbRaw  *sql.DB
	dbErr  error
)

func libraryDB(t *testing.T) (dependency.Repository, *sql.DB) {
	t.Helper()
	if os.Getenv("CI") != "1" {
		t.Skip("library folder DB tests run only against a disposable container (CI=1)")
	}
	host, port := os.Getenv("MYSQL_HOST"), os.Getenv("MYSQL_PORT")
	user, name := os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_DATABASE")
	if host == "" || port == "" || user == "" || name == "" {
		t.Skip("MYSQL_* of the disposable container are not set")
	}
	// A database of its own (grbpwr_library_test): store packages run in parallel, no -p 1.
	dsn, err := pkgdb.DSN("library")
	if err != nil {
		t.Fatalf("library DB tests: %v", err)
	}
	if err := testdbguard.CheckMySQLDSN(dsn); err != nil {
		t.Fatalf("library DB tests refuse to open MySQL: %v", err)
	}
	dbOnce.Do(func() {
		ctx := context.Background()
		if dbRaw, dbErr = sql.Open("mysql", dsn); dbErr != nil {
			return
		}
		if dbErr = dbRaw.Ping(); dbErr != nil {
			return
		}
		dbRep, dbErr = store.NewForTest(ctx, store.Config{DSN: dsn, Automigrate: true, MaxOpenConnections: 10, MaxIdleConnections: 5})
	})
	require.NoError(t, dbErr)
	require.NotNil(t, dbRep)
	return dbRep, dbRaw
}

// folderJanitor removes every folder a test made, whatever shape the moves left the tree in: pointers
// into the folders are cleared first, then leaves are deleted until nothing is left.
type folderJanitor struct {
	raw *sql.DB
	ids []int
}

func newJanitor(t *testing.T, raw *sql.DB) *folderJanitor {
	j := &folderJanitor{raw: raw}
	t.Cleanup(func() {
		for _, id := range j.ids {
			_, _ = raw.Exec(`UPDATE media SET lib_folder_id = NULL WHERE lib_folder_id = ?`, id)
			_, _ = raw.Exec(`UPDATE library_file SET folder_id = NULL WHERE folder_id = ?`, id)
		}
		for pass := 0; pass < entity.LibraryFolderMaxDepth+2; pass++ {
			for _, id := range j.ids {
				_, _ = raw.Exec(`DELETE FROM library_folder WHERE id = ?`, id)
			}
		}
	})
	return j
}

func (j *folderJanitor) track(f *entity.LibraryFolder) *entity.LibraryFolder {
	if f != nil {
		j.ids = append(j.ids, f.Id)
	}
	return f
}

func tag() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:10] }

func mustCreate(t *testing.T, lib dependency.Library, j *folderJanitor, parent int, name string) *entity.LibraryFolder {
	t.Helper()
	f, err := lib.CreateFolder(context.Background(), parent, name, 0)
	require.NoError(t, err, "create %q under %d", name, parent)
	return j.track(f)
}

func insertMedia(t *testing.T, raw *sql.DB) int {
	t.Helper()
	key := uuid.NewString()
	res, err := raw.Exec(`INSERT INTO media
		(full_size, full_size_width, full_size_height, thumbnail, thumbnail_width, thumbnail_height,
		 compressed, compressed_width, compressed_height)
		VALUES (?, 100, 100, ?, 10, 10, ?, 50, 50)`,
		"probe/"+key+"-full.png", "probe/"+key+"-thumb.png", "probe/"+key+"-small.png")
	require.NoError(t, err)
	id, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM media WHERE id = ?`, id) })
	return int(id)
}

func insertAdmin(t *testing.T, raw *sql.DB) (int, string) {
	t.Helper()
	name := "lib-" + tag()
	res, err := raw.Exec(`INSERT INTO admins (username, password_hash) VALUES (?, 'x')`, name)
	require.NoError(t, err)
	id, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM admins WHERE id = ?`, id) })
	return int(id), name
}

func randomSha() string {
	s := sha256.Sum256([]byte(uuid.NewString()))
	return hex.EncodeToString(s[:])
}

func insertTopic(t *testing.T, raw *sql.DB, project bool) int {
	t.Helper()
	kind := "plain"
	if project {
		kind = "project"
	}
	res, err := raw.Exec(`INSERT INTO file_topic (name, kind) VALUES (?, ?)`, "folder-"+tag(), kind)
	require.NoError(t, err)
	id, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM file_topic WHERE id = ?`, id) })
	return int(id)
}

// insertFile puts a library file; access 'people' with an uploader makes it visible to that uploader only.
func insertFile(t *testing.T, raw *sql.DB, ct, access, uploader string, folderID int) (int, string) {
	t.Helper()
	sha := randomSha()
	var folder any
	if folderID > 0 {
		folder = folderID
	}
	res, err := raw.Exec(`INSERT INTO library_file
		(object_key, file_name, content_type, size_bytes, sha256, uploaded_by, uploaded_by_id, access_level, folder_id)
		VALUES (CONCAT('files-library/test-', UUID_SHORT()), 'probe.png', ?, 10, ?, ?,
			(SELECT a.id FROM admins a WHERE a.username = ?), ?, ?)`,
		ct, sha, uploader, uploader, access, folder)
	require.NoError(t, err)
	id, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM library_file WHERE id = ?`, id) })
	return int(id), sha
}

func mediaFolder(t *testing.T, raw *sql.DB, id int) sql.NullInt64 {
	t.Helper()
	var f sql.NullInt64
	require.NoError(t, raw.QueryRow(`SELECT lib_folder_id FROM media WHERE id = ?`, id).Scan(&f))
	return f
}

func fileFolder(t *testing.T, raw *sql.DB, id int) sql.NullInt64 {
	t.Helper()
	var f sql.NullInt64
	require.NoError(t, raw.QueryRow(`SELECT folder_id FROM library_file WHERE id = ?`, id).Scan(&f))
	return f
}

func superCtx() context.Context {
	return authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{Super: true})
}

func TestFolderSiblingNamesAreUniqueCaseInsensitive(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	name := "Shoots " + tag()

	root := mustCreate(t, lib, j, 0, name)
	_, err := lib.CreateFolder(ctx, 0, strings.ToUpper(name), 0)
	require.ErrorIs(t, err, entity.ErrFolderNameTaken, "root siblings")

	child := mustCreate(t, lib, j, root.Id, "raw")
	_, err = lib.CreateFolder(ctx, root.Id, "  RAW ", 0)
	require.ErrorIs(t, err, entity.ErrFolderNameTaken, "nested siblings")

	other := mustCreate(t, lib, j, 0, "Other "+tag())
	mustCreate(t, lib, j, other.Id, "raw") // same name under a different parent is fine

	sib := mustCreate(t, lib, j, root.Id, "edits")
	_, err = lib.RenameFolder(ctx, sib.Id, "Raw")
	require.ErrorIs(t, err, entity.ErrFolderNameTaken, "rename onto a sibling")
	_, err = lib.MoveFolder(ctx, child.Id, other.Id)
	require.ErrorIs(t, err, entity.ErrFolderNameTaken, "move next to a same-named folder")

	renamed, err := lib.RenameFolder(ctx, sib.Id, "  Edits v2 ")
	require.NoError(t, err)
	require.Equal(t, "Edits v2", renamed.Name)
}

func TestFolderNameValidation(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, _, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	for _, bad := range []string{"", "   ", "a/b", "tab\there", strings.Repeat("x", entity.LibraryFolderNameMaxLen+1)} {
		_, err := lib.CreateFolder(ctx, 0, bad, 0)
		require.ErrorIs(t, err, entity.ErrFolderNameInvalid, "%q", bad)
	}
	_, err := lib.CreateFolder(ctx, 987654321, "orphan", 0)
	require.ErrorIs(t, err, entity.ErrFolderNotFound)
}

func TestFolderLabelsReplaceClearAndCascade(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	folder := mustCreate(t, lib, j, 0, "labels "+tag())
	a, b := insertTopic(t, raw, false), insertTopic(t, raw, true)

	got, err := lib.SetFolderLabels(ctx, folder.Id, "blue", []int{b, a, a})
	require.NoError(t, err)
	require.Equal(t, "blue", got.Color)
	require.Equal(t, []int{a, b}, got.TopicIds)

	got, err = lib.SetFolderLabels(ctx, folder.Id, "red", []int{b})
	require.NoError(t, err)
	require.Equal(t, "red", got.Color)
	require.Equal(t, []int{b}, got.TopicIds)

	_, err = lib.SetFolderLabels(ctx, folder.Id, "pink", nil)
	require.ErrorIs(t, err, entity.ErrFolderColorInvalid)
	_, err = lib.SetFolderLabels(ctx, folder.Id, "green", []int{987654321})
	require.ErrorIs(t, err, entity.ErrFolderTopicNotFound)
	unchanged, err := lib.RenameFolder(ctx, folder.Id, folder.Name)
	require.NoError(t, err)
	require.Equal(t, "red", unchanged.Color)
	require.Equal(t, []int{b}, unchanged.TopicIds)

	cleared, err := lib.SetFolderLabels(ctx, folder.Id, "", nil)
	require.NoError(t, err)
	require.Empty(t, cleared.Color)
	require.Empty(t, cleared.TopicIds)
	_, err = lib.SetFolderLabels(ctx, folder.Id, "purple", []int{a})
	require.NoError(t, err)
	parent := mustCreate(t, lib, j, 0, "labels parent "+tag())
	moved, err := lib.MoveFolder(ctx, folder.Id, parent.Id)
	require.NoError(t, err)
	require.Equal(t, "purple", moved.Color)
	require.Equal(t, []int{a}, moved.TopicIds)
	require.NoError(t, lib.DeleteFolder(ctx, folder.Id))
	var links int
	require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM library_folder_topic WHERE folder_id = ?`, folder.Id).Scan(&links))
	require.Zero(t, links, "folder delete cascades labels")
}

func TestListFoldersCarriesLabelsAndOwnMatch(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	topic := insertTopic(t, raw, false)
	project := insertTopic(t, raw, true)
	match := mustCreate(t, lib, j, 0, "Campaign "+tag())
	other := mustCreate(t, lib, j, 0, "Other "+tag())
	_, err := lib.SetFolderLabels(ctx, match.Id, "orange", []int{topic, project})
	require.NoError(t, err)

	find := func(filter entity.LibraryItemFilter, id int) entity.LibraryFolder {
		folders, err := lib.ListFolders(ctx, entity.LibraryBranches{}, filter)
		require.NoError(t, err)
		for _, folder := range folders {
			if folder.Id == id {
				return folder
			}
		}
		t.Fatalf("folder %d absent", id)
		return entity.LibraryFolder{}
	}
	plain := find(entity.LibraryItemFilter{}, match.Id)
	require.Equal(t, "orange", plain.Color)
	require.Equal(t, []int{topic, project}, plain.TopicIds)
	require.False(t, plain.Matches)
	require.True(t, find(entity.LibraryItemFilter{TopicIds: []int{topic, 987654321}}, match.Id).Matches,
		"folder topic chips use any")
	require.False(t, find(entity.LibraryItemFilter{TopicIds: []int{topic}}, other.Id).Matches)
	require.True(t, find(entity.LibraryItemFilter{ProjectTopicId: project}, match.Id).Matches)
	require.True(t, find(entity.LibraryItemFilter{Search: "  campaign  "}, match.Id).Matches)
	require.False(t, find(entity.LibraryItemFilter{Search: "no such name"}, match.Id).Matches)
	require.False(t, find(entity.LibraryItemFilter{Search: "campaign", ProjectTopicId: 987654321}, match.Id).Matches,
		"active folder axes compose")
}

func TestFolderZipTreeWalkAndNameDedupe(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	ownerID, owner := insertAdmin(t, raw)
	root := mustCreate(t, lib, j, 0, "zip "+tag())
	child := mustCreate(t, lib, j, root.Id, "nested")
	media := insertMedia(t, raw)
	_, err := raw.Exec(`UPDATE media SET lib_folder_id = ?, lib_file_name = 'same.jpg', lib_size_bytes = 12 WHERE id = ?`, root.Id, media)
	require.NoError(t, err)
	file, _ := insertFile(t, raw, "image/jpeg", "people", owner, root.Id)
	_, err = raw.Exec(`UPDATE library_file SET file_name = 'same.jpg', size_bytes = 8 WHERE id = ?`, file)
	require.NoError(t, err)
	deep, _ := insertFile(t, raw, "application/pdf", "team", owner, child.Id)
	_, err = raw.Exec(`UPDATE library_file SET file_name = 'deep.pdf', size_bytes = 5 WHERE id = ?`, deep)
	require.NoError(t, err)

	snapshot, err := lib.GetFolderZip(ctx, root.Id, entity.LibraryFolderZipAccess{
		Branches: entity.LibraryBranches{Media: true, Files: true}, AdminId: ownerID,
	})
	require.NoError(t, err)
	require.Equal(t, root.Id, snapshot.Root.Id)
	require.Len(t, snapshot.Folders, 2)
	require.Len(t, snapshot.Objects, 3)
	plan := libraryzip.PlanEntries(snapshot)
	paths := make([]string, 0, len(plan.Objects))
	for _, object := range plan.Objects {
		paths = append(paths, object.Path)
	}
	require.ElementsMatch(t, []string{"same.jpg", "same (2).jpg", "nested/deep.pdf"}, paths)
}

func TestFolderDepthLimit(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()

	parent := 0
	var chain []*entity.LibraryFolder
	for d := 1; d <= entity.LibraryFolderMaxDepth; d++ {
		name := fmt.Sprintf("d%d", d)
		if d == 1 {
			name = "depth " + tag()
		}
		f := mustCreate(t, lib, j, parent, name)
		chain = append(chain, f)
		parent = f.Id
	}
	_, err := lib.CreateFolder(ctx, parent, "d9", 0)
	require.ErrorIs(t, err, entity.ErrFolderDepth, "the ninth level")

	// A subtree of height 3 fits under depth 5 (5+3 = 8) and not under depth 6.
	x := mustCreate(t, lib, j, 0, "sub "+tag())
	y := mustCreate(t, lib, j, x.Id, "y")
	mustCreate(t, lib, j, y.Id, "z")
	_, err = lib.MoveFolder(ctx, x.Id, chain[5].Id)
	require.ErrorIs(t, err, entity.ErrFolderDepth, "subtree past the limit")
	moved, err := lib.MoveFolder(ctx, x.Id, chain[4].Id)
	require.NoError(t, err)
	require.EqualValues(t, chain[4].Id, moved.ParentId.Int64)
	require.Equal(t, 1, moved.ChildCount)

	back, err := lib.MoveFolder(ctx, x.Id, 0)
	require.NoError(t, err)
	require.False(t, back.ParentId.Valid, "0 moves to the root")
}

func TestFolderCycleRefused(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	a := mustCreate(t, lib, j, 0, "cycle "+tag())
	b := mustCreate(t, lib, j, a.Id, "b")
	c := mustCreate(t, lib, j, b.Id, "c")

	_, err := lib.MoveFolder(ctx, a.Id, a.Id)
	require.ErrorIs(t, err, entity.ErrFolderCycle, "into itself")
	_, err = lib.MoveFolder(ctx, a.Id, c.Id)
	require.ErrorIs(t, err, entity.ErrFolderCycle, "into its grandchild")
	_, err = lib.MoveFolder(ctx, 987654321, 0)
	require.ErrorIs(t, err, entity.ErrFolderNotFound)
	_, err = lib.MoveFolder(ctx, b.Id, 987654321)
	require.ErrorIs(t, err, entity.ErrFolderNotFound)
}

func TestFolderDeleteReleasesContents(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), context.Background()
	_, owner := insertAdmin(t, raw)

	empty := mustCreate(t, lib, j, 0, "empty "+tag())
	require.NoError(t, lib.DeleteFolder(ctx, empty.Id))
	require.ErrorIs(t, lib.DeleteFolder(ctx, empty.Id), entity.ErrFolderNotFound)

	// Subfolders move up to the deleted folder's parent, with their own contents.
	top := mustCreate(t, lib, j, 0, "top "+tag())
	mid := mustCreate(t, lib, j, top.Id, "mid")
	kid := mustCreate(t, lib, j, mid.Id, "kid")
	inKid := insertMedia(t, raw)
	_, err := raw.Exec(`UPDATE media SET lib_folder_id = ? WHERE id = ?`, kid.Id, inKid)
	require.NoError(t, err)

	// Media and a file nobody but its uploader can see go back to unfiled, not to the parent.
	m := insertMedia(t, raw)
	_, err = raw.Exec(`UPDATE media SET lib_folder_id = ? WHERE id = ?`, mid.Id, m)
	require.NoError(t, err)
	f, _ := insertFile(t, raw, "application/pdf", "people", owner, mid.Id)

	require.NoError(t, lib.DeleteFolder(ctx, mid.Id))
	var n int
	require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM library_folder WHERE id = ?`, mid.Id).Scan(&n))
	require.Zero(t, n)
	var parent sql.NullInt64
	require.NoError(t, raw.QueryRow(`SELECT parent_id FROM library_folder WHERE id = ?`, kid.Id).Scan(&parent))
	require.EqualValues(t, top.Id, parent.Int64, "kid moved up to top")
	require.EqualValues(t, kid.Id, mediaFolder(t, raw, inKid).Int64, "kid keeps its media")
	require.False(t, mediaFolder(t, raw, m).Valid, "media unfiled")
	var fileFolder sql.NullInt64
	require.NoError(t, raw.QueryRow(`SELECT folder_id FROM library_file WHERE id = ?`, f).Scan(&fileFolder))
	require.False(t, fileFolder.Valid, "hidden file unfiled")

	// A subfolder whose name is taken under the parent refuses the whole delete.
	a := mustCreate(t, lib, j, 0, "clash "+tag())
	mustCreate(t, lib, j, a.Id, "same")
	b := mustCreate(t, lib, j, a.Id, "holder")
	mustCreate(t, lib, j, b.Id, "same")
	require.ErrorIs(t, lib.DeleteFolder(ctx, b.Id), entity.ErrFolderNameTaken)
	require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM library_folder WHERE id = ?`, b.Id).Scan(&n))
	require.Equal(t, 1, n, "nothing changed")
}

func TestMoveLibraryItemsAllOrNothing(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	_, owner := insertAdmin(t, raw)
	dst := mustCreate(t, lib, j, 0, "dst "+tag())
	m1, m2 := insertMedia(t, raw), insertMedia(t, raw)
	f1, _ := insertFile(t, raw, "application/pdf", "team", owner, 0)

	_, err := lib.MoveItems(ctx, []entity.LibraryRef{
		{Source: entity.LibrarySourceMedia, Id: m1},
		{Source: entity.LibrarySourceFile, Id: f1},
		{Source: entity.LibrarySourceMedia, Id: 987654321},
	}, dst.Id)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.False(t, mediaFolder(t, raw, m1).Valid, "an unknown id moves nothing")
	require.False(t, fileFolder(t, raw, f1).Valid, "an unknown id moves nothing")

	_, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: m1}}, 987654321)
	require.ErrorIs(t, err, entity.ErrFolderNotFound)

	n, err := lib.MoveItems(ctx, []entity.LibraryRef{
		{Source: entity.LibrarySourceMedia, Id: m1},
		{Source: entity.LibrarySourceMedia, Id: m1}, // duplicates count once
		{Source: entity.LibrarySourceMedia, Id: m2},
		{Source: entity.LibrarySourceFile, Id: f1},
	}, dst.Id)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.EqualValues(t, dst.Id, mediaFolder(t, raw, m1).Int64)
	require.EqualValues(t, dst.Id, fileFolder(t, raw, f1).Int64)

	// Moving into the folder they are already in still counts them (no RowsAffected trap).
	n, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: m1}}, dst.Id)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Folder 0 takes them out.
	n, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: m2}, {Source: entity.LibrarySourceFile, Id: f1}}, 0)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.False(t, mediaFolder(t, raw, m2).Valid)
	require.False(t, fileFolder(t, raw, f1).Valid)
}

// A file the mover cannot see is NotFound inside the move tx, and the batch moves nothing.
func TestMoveLibraryItemsInvisibleFile(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j := rep.Library(), newJanitor(t, raw)
	_, owner := insertAdmin(t, raw)
	_, stranger := insertAdmin(t, raw)
	dst := mustCreate(t, lib, j, 0, "vis "+tag())
	m := insertMedia(t, raw)
	hidden, _ := insertFile(t, raw, "application/pdf", "people", owner, 0)

	strangerCtx := authsrv.PutAdminUsername(authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{}), stranger)
	_, err := lib.MoveItems(strangerCtx, []entity.LibraryRef{
		{Source: entity.LibrarySourceMedia, Id: m},
		{Source: entity.LibrarySourceFile, Id: hidden},
	}, dst.Id)
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.False(t, mediaFolder(t, raw, m).Valid)
	require.False(t, fileFolder(t, raw, hidden).Valid)

	ownerCtx := authsrv.PutAdminUsername(authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{}), owner)
	n, err := lib.MoveItems(ownerCtx, []entity.LibraryRef{{Source: entity.LibrarySourceFile, Id: hidden}}, dst.Id)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

// Move and Delete racing on one folder never leave an item pointing at a deleted folder: media has no
// FK on lib_folder_id, so the FOR SHARE / FOR UPDATE pair is the only guard.
func TestFolderConcurrentMoveVsDeleteNeverDangles(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j := rep.Library(), newJanitor(t, raw)
	ctx := superCtx()

	for i := 0; i < 15; i++ {
		f := mustCreate(t, lib, j, 0, fmt.Sprintf("race %d %s", i, tag()))
		m := insertMedia(t, raw)
		var wg sync.WaitGroup
		var moveErr, delErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, moveErr = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: m}}, f.Id)
		}()
		go func() {
			defer wg.Done()
			delErr = lib.DeleteFolder(ctx, f.Id)
		}()
		wg.Wait()

		var exists int
		require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM library_folder WHERE id = ?`, f.Id).Scan(&exists))
		require.NoError(t, delErr, "round %d", i)
		require.Zero(t, exists, "round %d", i)
		require.False(t, mediaFolder(t, raw, m).Valid, "round %d: media points at a deleted folder (move=%v)", i, moveErr)
		require.True(t, moveErr == nil || errors.Is(moveErr, entity.ErrFolderNotFound), "round %d: move %v", i, moveErr)
	}
}
