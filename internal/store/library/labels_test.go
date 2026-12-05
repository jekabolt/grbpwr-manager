package library_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func fileColor(t *testing.T, raw *sql.DB, id int) sql.NullString {
	t.Helper()
	var c sql.NullString
	require.NoError(t, raw.QueryRow(`SELECT color FROM library_file WHERE id = ?`, id).Scan(&c))
	return c
}

func folderColor(t *testing.T, raw *sql.DB, id int) sql.NullString {
	t.Helper()
	var c sql.NullString
	require.NoError(t, raw.QueryRow(`SELECT color FROM library_folder WHERE id = ?`, id).Scan(&c))
	return c
}

func linkSet(t *testing.T, raw *sql.DB, table, col string, id int) []int {
	t.Helper()
	rows, err := raw.Query(`SELECT topic_id FROM `+table+` WHERE `+col+` = ? ORDER BY topic_id`, id)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []int
	for rows.Next() {
		var v int
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

func fileTopics(t *testing.T, raw *sql.DB, id int) []int {
	return linkSet(t, raw, "library_file_topic", "file_id", id)
}

func folderTopics(t *testing.T, raw *sql.DB, id int) []int {
	return linkSet(t, raw, "library_folder_topic", "folder_id", id)
}

func TestLabelItemsDeltasOnFilesAndFolders(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	a, b, c := insertTopic(t, raw, false), insertTopic(t, raw, false), insertTopic(t, raw, true)
	f1, _ := insertFile(t, raw, "image/png", "team", "", 0)
	f2, _ := insertFile(t, raw, "application/pdf", "team", "", 0)
	d1 := mustCreate(t, lib, j, 0, "lbl "+tag())
	d2 := mustCreate(t, lib, j, 0, "lbl "+tag())
	// f2 already carries c with a role-less link; d2 carries c: removing a must not disturb c.
	_, err := raw.Exec(`INSERT INTO library_file_topic (file_id, topic_id) VALUES (?, ?)`, f2, c)
	require.NoError(t, err)
	_, err = lib.SetFolderLabels(ctx, d2.Id, "grey", []int{c})
	require.NoError(t, err)

	ids, err := lib.LabelItems(ctx, entity.LibraryLabelChange{
		FileIds: []int{f1, f2, f1}, FolderIds: []int{d1.Id, d2.Id},
		SetColor: true, Color: "blue", AddTopicIds: []int{a, b},
	})
	require.NoError(t, err)
	require.Empty(t, ids)
	for _, f := range []int{f1, f2} {
		require.Equal(t, "blue", fileColor(t, raw, f).String)
	}
	for _, d := range []int{d1.Id, d2.Id} {
		require.Equal(t, "blue", folderColor(t, raw, d).String)
	}
	require.Equal(t, []int{a, b}, fileTopics(t, raw, f1))
	require.Equal(t, []int{a, b, c}, fileTopics(t, raw, f2))
	require.Equal(t, []int{a, b}, folderTopics(t, raw, d1.Id))
	require.Equal(t, []int{a, b, c}, folderTopics(t, raw, d2.Id))

	// Idempotent add, remove touches only the named topic, set_color=false keeps colours.
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{
		FileIds: []int{f1, f2}, FolderIds: []int{d1.Id, d2.Id},
		AddTopicIds: []int{b}, RemoveTopicIds: []int{a},
	})
	require.NoError(t, err)
	require.Equal(t, []int{b}, fileTopics(t, raw, f1))
	require.Equal(t, []int{b, c}, fileTopics(t, raw, f2))
	require.Equal(t, []int{b}, folderTopics(t, raw, d1.Id))
	require.Equal(t, []int{b, c}, folderTopics(t, raw, d2.Id))
	require.Equal(t, "blue", fileColor(t, raw, f1).String)
	require.Equal(t, "blue", folderColor(t, raw, d1.Id).String)

	// Colour "" clears to NULL; the read path carries the colour.
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{FileIds: []int{f1}, FolderIds: []int{d1.Id}, SetColor: true})
	require.NoError(t, err)
	require.False(t, fileColor(t, raw, f1).Valid)
	require.False(t, folderColor(t, raw, d1.Id).Valid)
	got, err := rep.Files().GetFileById(ctx, f2)
	require.NoError(t, err)
	require.Equal(t, "blue", got.Color.String)

	// Bad colour word.
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{FileIds: []int{f1}, SetColor: true, Color: "pink"})
	require.ErrorIs(t, err, entity.ErrFolderColorInvalid)
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{FileIds: []int{f1}, AddTopicIds: []int{a}, RemoveTopicIds: []int{a}})
	require.ErrorIs(t, err, entity.ErrLibraryLabelTopicConflict)
}

func TestLabelItemsRollsBackOnUnknownIds(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	a := insertTopic(t, raw, false)
	f, _ := insertFile(t, raw, "image/png", "team", "", 0)
	d := mustCreate(t, lib, j, 0, "lbl "+tag())
	name := "lbl-new-" + tag()
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM file_topic WHERE name = ?`, name) })

	cases := map[string]struct {
		change entity.LibraryLabelChange
		want   error
	}{
		"unknown file":   {entity.LibraryLabelChange{FileIds: []int{f, 987654321}}, entity.ErrLibraryLabelFileNotFound},
		"unknown folder": {entity.LibraryLabelChange{FolderIds: []int{d.Id, 987654321}}, entity.ErrFolderNotFound},
		"unknown topic":  {entity.LibraryLabelChange{AddTopicIds: []int{a, 987654321}}, entity.ErrFolderTopicNotFound},
		"unknown removed topic": {entity.LibraryLabelChange{RemoveTopicIds: []int{987654321}},
			entity.ErrFolderTopicNotFound},
	}
	for label, tc := range cases {
		ch := tc.change
		if ch.FileIds == nil {
			ch.FileIds = []int{f}
		}
		if ch.FolderIds == nil {
			ch.FolderIds = []int{d.Id}
		}
		ch.SetColor, ch.Color = true, "red"
		if ch.AddTopicIds == nil {
			ch.AddTopicIds = []int{a}
		}
		ch.NewTopics = []string{name}
		_, err := lib.LabelItems(ctx, ch)
		require.ErrorIs(t, err, tc.want, label)
		require.False(t, fileColor(t, raw, f).Valid, label)
		require.False(t, folderColor(t, raw, d.Id).Valid, label)
		require.Empty(t, fileTopics(t, raw, f), label)
		require.Empty(t, folderTopics(t, raw, d.Id), label)
		var n int
		require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM file_topic WHERE name = ?`, name).Scan(&n))
		require.Zero(t, n, "%s: new topic rolled back", label)
	}
}

func TestLabelItemsNewTopicCreatedOnceAndReused(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	f, _ := insertFile(t, raw, "image/png", "team", "", 0)
	d := mustCreate(t, lib, j, 0, "lbl "+tag())
	name := "lbl-new-" + tag()
	existing := insertTopic(t, raw, false)
	var existingName string
	require.NoError(t, raw.QueryRow(`SELECT name FROM file_topic WHERE id = ?`, existing).Scan(&existingName))
	t.Cleanup(func() { _, _ = raw.Exec(`DELETE FROM file_topic WHERE name = ?`, name) })

	ids, err := lib.LabelItems(ctx, entity.LibraryLabelChange{
		FileIds: []int{f}, FolderIds: []int{d.Id}, NewTopics: []string{name, existingName, name},
	})
	require.NoError(t, err)
	require.Len(t, ids, 3)
	require.Equal(t, ids[0], ids[2], "same name, same topic")
	require.Equal(t, existing, ids[1], "an existing name resolves to the existing topic")
	again, err := lib.LabelItems(ctx, entity.LibraryLabelChange{FileIds: []int{f}, NewTopics: []string{name}})
	require.NoError(t, err)
	require.Equal(t, []int{ids[0]}, again)
	var n int
	require.NoError(t, raw.QueryRow(`SELECT COUNT(*) FROM file_topic WHERE name = ?`, name).Scan(&n))
	require.Equal(t, 1, n)
	want := []int{ids[0], existing}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	require.Equal(t, want, fileTopics(t, raw, f))
	require.Equal(t, want, folderTopics(t, raw, d.Id))
}

func TestLabelItemsInvisibleFileIsNotFound(t *testing.T) {
	rep, raw := libraryDB(t)
	lib := rep.Library()
	_, owner := insertAdmin(t, raw)
	_, stranger := insertAdmin(t, raw)
	hidden, _ := insertFile(t, raw, "application/pdf", "people", owner, 0)
	strangerCtx := authsrv.PutAdminUsername(authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{}), stranger)
	_, err := lib.LabelItems(strangerCtx, entity.LibraryLabelChange{FileIds: []int{hidden}, SetColor: true, Color: "green"})
	require.ErrorIs(t, err, entity.ErrLibraryLabelFileNotFound)
	require.False(t, fileColor(t, raw, hidden).Valid)

	ownerCtx := authsrv.PutAdminUsername(authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{}), owner)
	_, err = lib.LabelItems(ownerCtx, entity.LibraryLabelChange{FileIds: []int{hidden}, SetColor: true, Color: "green"})
	require.NoError(t, err)
	require.Equal(t, "green", fileColor(t, raw, hidden).String)
}

func mediaColor(t *testing.T, raw *sql.DB, id int) sql.NullString {
	t.Helper()
	var c sql.NullString
	require.NoError(t, raw.QueryRow(`SELECT lib_color FROM media WHERE id = ?`, id).Scan(&c))
	return c
}

func mediaTopics(t *testing.T, raw *sql.DB, id int) []int {
	return linkSet(t, raw, "library_media_topic", "media_id", id)
}

// Photos take the same deltas as files and folders, on their own row, mixed in one call.
func TestLabelItemsDeltasOnPhotos(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	a, b := insertTopic(t, raw, false), insertTopic(t, raw, false)
	m1, m2 := insertMedia(t, raw), insertMedia(t, raw)
	f, _ := insertFile(t, raw, "image/png", "team", "", 0)
	d := mustCreate(t, lib, j, 0, "lbl "+tag())

	_, err := lib.LabelItems(ctx, entity.LibraryLabelChange{
		MediaIds: []int{m1, m2, m1}, FileIds: []int{f}, FolderIds: []int{d.Id},
		SetColor: true, Color: "red", AddTopicIds: []int{a, b},
	})
	require.NoError(t, err)
	for _, m := range []int{m1, m2} {
		require.Equal(t, "red", mediaColor(t, raw, m).String)
		require.Equal(t, []int{a, b}, mediaTopics(t, raw, m))
	}
	require.Equal(t, "red", fileColor(t, raw, f).String)
	require.Equal(t, []int{a, b}, fileTopics(t, raw, f))
	require.Equal(t, "red", folderColor(t, raw, d.Id).String)

	// Remove touches only the named topic; set_color=false keeps the colour; "" clears it.
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m1}, RemoveTopicIds: []int{a}})
	require.NoError(t, err)
	require.Equal(t, []int{b}, mediaTopics(t, raw, m1))
	require.Equal(t, []int{a, b}, mediaTopics(t, raw, m2))
	require.Equal(t, "red", mediaColor(t, raw, m1).String)
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m2}, SetColor: true})
	require.NoError(t, err)
	require.False(t, mediaColor(t, raw, m2).Valid)

	// The read path: colour on the media row (SELECT *), topics by name.
	got, err := rep.Media().GetMediaByIds(ctx, []int{m1, m2})
	require.NoError(t, err)
	require.Equal(t, "red", got[m1].Color.String)
	require.False(t, got[m2].Color.Valid)
	topics, err := lib.MediaTopics(ctx, []int{m1, m2, 987654321})
	require.NoError(t, err)
	require.Len(t, topics[m1], 1)
	require.Equal(t, b, topics[m1][0].Id)
	require.NotEmpty(t, topics[m1][0].Name)
	require.Len(t, topics[m2], 2)
	require.NotContains(t, topics, 987654321)

	// A photo that is not in this team's database refuses the whole call.
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{
		MediaIds: []int{m1, 987654321}, FileIds: []int{f}, SetColor: true, Color: "blue", AddTopicIds: []int{a},
	})
	require.ErrorIs(t, err, entity.ErrLibraryLabelMediaNotFound)
	require.Equal(t, "red", mediaColor(t, raw, m1).String)
	require.Equal(t, []int{b}, mediaTopics(t, raw, m1))
	require.Equal(t, "red", fileColor(t, raw, f).String)
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{-1}, SetColor: true})
	require.ErrorIs(t, err, entity.ErrLibraryLabelMediaNotFound)
}

// A topic merge moves photo links; deleting the topic or the photo drops them (labels, not usage).
func TestPhotoTopicLinksFollowMergeAndDeletes(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, ctx := rep.Library(), superCtx()
	src, dst, gone := insertTopic(t, raw, false), insertTopic(t, raw, false), insertTopic(t, raw, false)
	m1, m2 := insertMedia(t, raw), insertMedia(t, raw)
	_, err := lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m1, m2}, AddTopicIds: []int{src, gone}})
	require.NoError(t, err)
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m2}, AddTopicIds: []int{dst}})
	require.NoError(t, err)

	_, err = rep.Files().MergeTopics(ctx, src, dst)
	require.NoError(t, err)
	require.ElementsMatch(t, []int{dst, gone}, mediaTopics(t, raw, m1))
	require.ElementsMatch(t, []int{dst, gone}, mediaTopics(t, raw, m2))

	_, err = rep.Files().DeleteTopic(ctx, gone)
	require.NoError(t, err, "a topic only photos carry is not «in use»")
	require.Equal(t, []int{dst}, mediaTopics(t, raw, m1))

	_, err = raw.Exec(`DELETE FROM media WHERE id = ?`, m1)
	require.NoError(t, err)
	require.Empty(t, mediaTopics(t, raw, m1))
	require.Equal(t, []int{dst}, mediaTopics(t, raw, m2))
}

// Tags list newest interaction first: a label write, a filter pick, a folder relabel and a rename
// each move the tag to the top; never-used tags follow.
func TestTopicsListMostRecentlyUsedFirst(t *testing.T) {
	rep, raw := libraryDB(t)
	lib, j, ctx := rep.Library(), newJanitor(t, raw), superCtx()
	a, b, c := insertTopic(t, raw, false), insertTopic(t, raw, false), insertTopic(t, raw, false)
	m := insertMedia(t, raw)
	d := mustCreate(t, lib, j, 0, "recent "+tag())
	first := func() int {
		t.Helper()
		topics, _, _, err := rep.Files().ListTopics(ctx, false)
		require.NoError(t, err)
		for _, tp := range topics {
			if tp.Id == a || tp.Id == b || tp.Id == c {
				return tp.Id
			}
		}
		t.Fatal("test topics not listed")
		return 0
	}
	step := func() { time.Sleep(5 * time.Millisecond) }

	_, err := lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m}, AddTopicIds: []int{b}})
	require.NoError(t, err)
	require.Equal(t, b, first(), "added to a photo")
	step()
	require.NoError(t, lib.TouchTopics(ctx, []int{a}))
	require.Equal(t, a, first(), "picked as a filter")
	step()
	_, err = lib.SetFolderLabels(ctx, d.Id, "", []int{c})
	require.NoError(t, err)
	require.Equal(t, c, first(), "set on a folder")
	step()
	_, err = lib.LabelItems(ctx, entity.LibraryLabelChange{MediaIds: []int{m}, RemoveTopicIds: []int{b}})
	require.NoError(t, err)
	require.Equal(t, b, first(), "removed from a photo")
	step()
	require.NoError(t, rep.Files().RenameTopic(ctx, a, "renamed-"+tag(), ""))
	require.Equal(t, a, first(), "renamed")
}
