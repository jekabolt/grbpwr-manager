package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestNoteContentSaves — the note save log (0509): one row per successful save in the write
// transaction (creating a note with text included, an empty note not), none on a conflict, newest
// first, the since filter strict, the author pair as file comments carry it, and the rows go with the
// file.
func TestNoteContentSaves(t *testing.T) {
	filesGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	anna := "notesave-anna-" + suffix
	nikolay := "notesave-nikolay-" + suffix // no account: author_id stays NULL
	res, err := testDB.ExecContext(ctx, `INSERT INTO admins (username, password_hash) VALUES (?, 'x')`, anna)
	require.NoError(t, err)
	annaID, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM admins WHERE id = ?`, annaID) })

	topic := insertFileTopicFixture(ctx, t, "test-note-saves")

	createNote := func(text, author string) int {
		insert := &entity.LibraryNoteInsert{
			LibraryFileInsert: entity.LibraryFileInsert{
				ObjectKey:   noteObjectKey(t, "create"),
				FileName:    "журнал сохранений.md",
				ContentType: "text/markdown",
				SizeBytes:   int64(len(text)),
				Sha256:      noteSha(text),
				UploadedBy:  author,
			},
			ContentExcerpt: text,
		}
		if text != "" {
			insert.ContentUpdatedBy = author
			insert.ContentUpdatedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
		}
		id, err := s.Files().CreateNote(ctx, insert, []int{topic}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = testDB.Exec(`DELETE FROM library_file WHERE id = ?`, id) })
		return id
	}
	save := func(fileID int, text, base, author string) *entity.LibraryNoteSaveResult {
		res, err := s.Files().SaveNoteContent(ctx, entity.LibraryNoteSave{
			FileId:         fileID,
			BaseSha256:     base,
			ObjectKey:      noteObjectKey(t, "save"),
			Sha256:         noteSha(text),
			SizeBytes:      int64(len(text)),
			ContentExcerpt: text,
			EditedBy:       author,
		})
		require.NoError(t, err)
		return res
	}
	list := func(fileID int, since time.Time) []entity.NoteContentSave {
		saves, err := s.Files().ListNoteContentSaves(ctx, fileID, since)
		require.NoError(t, err)
		return saves
	}
	authorIDs := func(fileID int) []sql.NullInt64 {
		rows, err := testDB.QueryContext(ctx,
			`SELECT author_id FROM note_content_save WHERE file_id = ? ORDER BY id DESC`, fileID)
		require.NoError(t, err)
		defer rows.Close()
		var ids []sql.NullInt64
		for rows.Next() {
			var id sql.NullInt64
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}

	t.Run("an empty note was saved by nobody", func(t *testing.T) {
		id := createNote("", anna)
		require.Empty(t, list(id, time.Time{}))
	})

	t.Run("a note created with text logs its creator", func(t *testing.T) {
		const text = "# план\n\nснимаем в четверг"
		id := createNote(text, anna)
		saves := list(id, time.Time{})
		require.Len(t, saves, 1)
		require.Equal(t, anna, saves[0].Author)
		require.Equal(t, noteSha(text), saves[0].Sha256)
		require.False(t, saves[0].SavedAt.IsZero())
	})

	t.Run("two saves by two authors, a conflict writes nothing, since is strict", func(t *testing.T) {
		id := createNote("", anna)

		const first = "черновик анны"
		require.False(t, save(id, first, noteSha(""), anna).Conflict)
		const second = "правка николая"
		require.False(t, save(id, second, noteSha(first), nikolay).Conflict)

		saves := list(id, time.Time{})
		require.Len(t, saves, 2)
		require.Equal(t, nikolay, saves[0].Author, "newest first")
		require.Equal(t, noteSha(second), saves[0].Sha256)
		require.Equal(t, anna, saves[1].Author)
		require.Equal(t, noteSha(first), saves[1].Sha256)

		ids := authorIDs(id)
		require.Len(t, ids, 2)
		require.False(t, ids[0].Valid, "an author without an account has no live link")
		require.True(t, ids[1].Valid)
		require.Equal(t, annaID, ids[1].Int64)

		// A save from a stale base conflicts: the row does not move, and the log does not either.
		require.True(t, save(id, "опоздавшая версия", noteSha(first), anna).Conflict)
		require.Len(t, list(id, time.Time{}), 2)

		// Anna's save goes a minute back, so the two saves cannot share a millisecond.
		_, err := testDB.ExecContext(ctx,
			`UPDATE note_content_save SET saved_at = saved_at - INTERVAL 1 MINUTE WHERE file_id = ? AND author = ?`, id, anna)
		require.NoError(t, err)
		saves = list(id, time.Time{})
		require.Len(t, saves, 2)

		after := list(id, saves[1].SavedAt)
		require.Len(t, after, 1, "since is strict: anna's own save is not after itself")
		require.Equal(t, nikolay, after[0].Author)
		require.Empty(t, list(id, saves[0].SavedAt))
	})

	t.Run("the log goes with the file", func(t *testing.T) {
		id := createNote("будет удалена", anna)
		require.Len(t, list(id, time.Time{}), 1)
		_, err := testDB.ExecContext(ctx, `DELETE FROM library_file WHERE id = ?`, id)
		require.NoError(t, err)
		require.Empty(t, list(id, time.Time{}))
	})
}
