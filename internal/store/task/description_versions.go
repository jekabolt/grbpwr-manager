package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// taskDescriptionVersionColumns is the one column list of task_description_version reads: the entity
// is StructScan-ed, so a star would break every read the day a column is added.
const taskDescriptionVersionColumns = `id, task_id, author, author_id, description, restored, created_at, updated_at`

// The list returns full texts; a cap keeps a hot description (two people autosaving in turn) from
// growing one response without bound. History older than this is kept, just not listed.
const taskDescriptionVersionListLimit = 200

// latestDescriptionVersion is the latest version of a task description with the two facts the
// session rule needs, both computed by the database (one clock, one account lookup).
type latestDescriptionVersion struct {
	Id          int    `db:"id"`
	Description string `db:"description"`
	// SameAuthor: the same username AND the same live account link as the current writer. A name
	// alone is not enough — admins.username is freed when an account is deleted (doctrine 0339).
	SameAuthor bool `db:"same_author"`
	// InSession: the latest save is within entity.TaskDescriptionSessionWindow of now.
	InSession bool `db:"in_session"`
	// Restored: the latest version is a restore; a later save never folds into it (0511).
	Restored bool `db:"restored"`
}

// recordTaskDescriptionVersion records the description just written to task taskID. It must run in
// the task write transaction, after the write (the task row is already locked by it, so two writers
// of one task serialize here).
//
//   - the trimmed text equals the latest version's → nothing (also: no versions yet and empty text);
//   - the latest version has the same author and was saved within the session window → that
//     version takes the new text and updated_at (one edit session = one version: the client
//     autosaves about every second while typing);
//   - otherwise a new version, written by author (the caller's username).
//
// restore (a restore of an older version, owner 17.12) is always a new version marked restored,
// even inside the session, and the session rule above never updates a restored version: the
// restore stays its own line between the edits around it.
//
// An empty description after a non-empty one is a real version with text "".
func recordTaskDescriptionVersion(ctx context.Context, db dependency.DB, taskID int, description sql.NullString, author string, restore bool) error {
	text := ""
	if description.Valid {
		text = description.String
	}
	latest, err := storeutil.QueryNamedOne[latestDescriptionVersion](ctx, db, `
		SELECT v.id, v.description, v.restored,
			(v.author = :author AND v.author_id <=> (SELECT a.id FROM admins a WHERE a.username = :author)) AS same_author,
			(v.updated_at >= CURRENT_TIMESTAMP(3) - INTERVAL :windowSeconds SECOND) AS in_session
		FROM task_description_version v
		WHERE v.task_id = :taskId
		ORDER BY v.id DESC
		LIMIT 1
		FOR UPDATE`, map[string]any{
		"taskId":        taskID,
		"author":        author,
		"windowSeconds": int(entity.TaskDescriptionSessionWindow.Seconds()),
	})
	hasLatest := true
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to read latest task description version: %w", err)
		}
		hasLatest = false
	}
	// Compared in Go, not in SQL: the column collation is case-insensitive and pads spaces, and a
	// case-only edit is a real edit.
	previous := ""
	if hasLatest {
		previous = latest.Description
	}
	if strings.TrimSpace(text) == strings.TrimSpace(previous) {
		return nil
	}
	if !restore && hasLatest && latest.SameAuthor && latest.InSession && !latest.Restored {
		if err := storeutil.ExecNamed(ctx, db, `
			UPDATE task_description_version
			SET description = :description, updated_at = CURRENT_TIMESTAMP(3)
			WHERE id = :id`, map[string]any{"id": latest.Id, "description": text}); err != nil {
			return fmt.Errorf("failed to update task description version: %w", err)
		}
		return nil
	}
	// The two halves of authorship are written by one statement, the way AddTaskComment does: the
	// live link is derived from the same username, never passed separately.
	if err := storeutil.ExecNamed(ctx, db, `
		INSERT INTO task_description_version (task_id, author, author_id, description, restored)
		VALUES (:taskId, :author, (SELECT a.id FROM admins a WHERE a.username = :author), :description, :restored)`,
		map[string]any{"taskId": taskID, "author": author, "description": text, "restored": restore}); err != nil {
		return fmt.Errorf("failed to insert task description version: %w", err)
	}
	return nil
}

// ListTaskDescriptionVersions returns a task's description versions, newest first, with full texts.
// A missing task has no versions (empty list), as ListTaskComments.
func (s *Store) ListTaskDescriptionVersions(ctx context.Context, taskID int) ([]entity.TaskDescriptionVersion, error) {
	versions, err := storeutil.QueryListNamed[entity.TaskDescriptionVersion](ctx, s.DB,
		`SELECT `+taskDescriptionVersionColumns+` FROM task_description_version WHERE task_id = :taskId ORDER BY id DESC LIMIT `+strconv.Itoa(taskDescriptionVersionListLimit),
		map[string]any{"taskId": taskID})
	if err != nil {
		return nil, fmt.Errorf("can't list task description versions: %w", err)
	}
	return versions, nil
}

// GetTaskDescriptionVersion returns one version of a task's description. sql.ErrNoRows (wrapped) when
// there is no such version or it belongs to another task.
func (s *Store) GetTaskDescriptionVersion(ctx context.Context, taskID, versionID int) (*entity.TaskDescriptionVersion, error) {
	v, err := storeutil.QueryNamedOne[entity.TaskDescriptionVersion](ctx, s.DB,
		`SELECT `+taskDescriptionVersionColumns+` FROM task_description_version WHERE id = :id AND task_id = :taskId`,
		map[string]any{"id": versionID, "taskId": taskID})
	if err != nil {
		return nil, fmt.Errorf("can't get task description version: %w", err)
	}
	return &v, nil
}
