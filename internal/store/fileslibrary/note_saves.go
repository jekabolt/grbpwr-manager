package fileslibrary

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// noteContentSaveColumns is the one column list of note_content_save reads: the entity is
// StructScan-ed, so a star would break every read the day a column is added.
const noteContentSaveColumns = `id, author, sha256, saved_at`

// noteContentSaveListLimit caps one answer. The client asks only for the saves since its draft was
// started; a cap keeps a note autosaved by two people in turn from growing a response without bound.
// Older rows are kept, just not listed.
const noteContentSaveListLimit = 200

// recordNoteContentSave logs one successful write of a note's text (0509). It must run in the note
// write transaction, after the write: the row of library_file is already locked by it, so the log
// and the row cannot disagree about who saved. Never called on a conflict — nothing was saved then.
//
// The two halves of authorship are written by one statement, the way AddComment does: the live
// link is derived from the same username, never passed separately.
func recordNoteContentSave(ctx context.Context, db dependency.DB, fileID int, author, sha256 string) error {
	if err := storeutil.ExecNamed(ctx, db, `
		INSERT INTO note_content_save (file_id, author, author_id, sha256)
		VALUES (:fileId, :author, (SELECT a.id FROM admins a WHERE a.username = :author), :sha256)`,
		map[string]any{"fileId": fileID, "author": author, "sha256": sha256}); err != nil {
		return fmt.Errorf("failed to insert note content save: %w", err)
	}
	return nil
}

// ListNoteContentSaves returns the saves of a note's text, newest first. A zero since lists all of
// them; otherwise only those saved strictly after it. A missing file has no saves (empty list) —
// visibility is the caller's: it reads the note row (GetNote) first.
func (s *Store) ListNoteContentSaves(ctx context.Context, fileID int, since time.Time) ([]entity.NoteContentSave, error) {
	params := map[string]any{"fileId": fileID}
	where := `file_id = :fileId`
	if !since.IsZero() {
		where += ` AND saved_at > :since`
		params["since"] = since.UTC()
	}
	saves, err := storeutil.QueryListNamed[entity.NoteContentSave](ctx, s.DB,
		`SELECT `+noteContentSaveColumns+` FROM note_content_save WHERE `+where+
			` ORDER BY saved_at DESC, id DESC LIMIT `+strconv.Itoa(noteContentSaveListLimit),
		params)
	if err != nil {
		return nil, fmt.Errorf("can't list note content saves: %w", err)
	}
	return saves, nil
}
