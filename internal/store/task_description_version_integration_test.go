package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestTaskDescriptionVersions — description history (0504): one version per edit session of one
// author, a new one for another author or after the 10-minute window, none for an unchanged
// (trimmed) text, an empty text after a non-empty one is a version, and versions go with the task;
// a restore is a version of its own that later saves never fold into (0511).
func TestTaskDescriptionVersions(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	alice := "desc-alice-" + suffix
	bob := "desc-bob-" + suffix // no account: author_id stays NULL
	res, err := testDB.ExecContext(ctx, `INSERT INTO admins (username, password_hash) VALUES (?, 'x')`, alice)
	require.NoError(t, err)
	aliceID, err := res.LastInsertId()
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM admins WHERE id = ?`, aliceID) })

	desc := func(text string) sql.NullString {
		if text == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: text, Valid: true}
	}
	content := func(text string) *entity.TaskInsert {
		return &entity.TaskInsert{
			Title:       "description history " + suffix,
			Description: desc(text),
			Priority:    entity.TaskPriorityUnknown,
		}
	}
	addTask := func(text, author string) int {
		id, err := s.Tasks().AddTask(ctx, &entity.Task{
			TaskInsert: *content(text),
			Board:      entity.TaskBoardDesign,
			Status:     entity.TaskStatusTodo,
			CreatedBy:  author,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE id = ?`, id) })
		return id
	}
	list := func(taskID int) []entity.TaskDescriptionVersion {
		vs, err := s.Tasks().ListTaskDescriptionVersions(ctx, taskID)
		require.NoError(t, err)
		return vs
	}
	// age moves the latest version's last save back past the session window.
	age := func(taskID int) {
		_, err := testDB.ExecContext(ctx, `
			UPDATE task_description_version SET updated_at = updated_at - INTERVAL 11 MINUTE
			WHERE task_id = ? ORDER BY id DESC LIMIT 1`, taskID)
		require.NoError(t, err)
	}

	t.Run("create with empty description writes nothing", func(t *testing.T) {
		id := addTask("", alice)
		require.Empty(t, list(id))
		// Saving the empty text again is still nothing.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content(""), alice))
		require.Empty(t, list(id))
	})

	t.Run("create, same author within window coalesces, equal text is nothing", func(t *testing.T) {
		id := addTask("first", alice)
		vs := list(id)
		require.Len(t, vs, 1)
		require.Equal(t, "first", vs[0].Description)
		require.Equal(t, alice, vs[0].Author)
		require.True(t, vs[0].AuthorId.Valid)
		require.EqualValues(t, aliceID, vs[0].AuthorId.Int32)

		for _, text := range []string{"first s", "first se", "first session"} {
			require.NoError(t, s.Tasks().UpdateTask(ctx, id, content(text), alice))
		}
		vs = list(id)
		require.Len(t, vs, 1, "autosaves of one session are one version")
		require.Equal(t, "first session", vs[0].Description)
		require.False(t, vs[0].UpdatedAt.Before(vs[0].CreatedAt))

		// Equal after trim: no row, no text change.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("  first session \n"), bob))
		vs = list(id)
		require.Len(t, vs, 1)
		require.Equal(t, "first session", vs[0].Description)

		// A case-only edit is an edit (the column collation would call it equal).
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("First session"), alice))
		vs = list(id)
		require.Len(t, vs, 1)
		require.Equal(t, "First session", vs[0].Description)
	})

	t.Run("other author is a new version", func(t *testing.T) {
		id := addTask("alice wrote", alice)
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("bob edited"), bob))
		vs := list(id)
		require.Len(t, vs, 2)
		require.Equal(t, "bob edited", vs[0].Description, "newest first")
		require.Equal(t, bob, vs[0].Author)
		require.False(t, vs[0].AuthorId.Valid, "bob has no account")
		require.Equal(t, "alice wrote", vs[1].Description)

		// bob keeps typing: his session.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("bob edited more"), bob))
		vs = list(id)
		require.Len(t, vs, 2)
		require.Equal(t, "bob edited more", vs[0].Description)

		// Back to alice: her old version is not the latest, so a new one.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("alice again"), alice))
		require.Len(t, list(id), 3)
	})

	t.Run("after the window is a new version", func(t *testing.T) {
		id := addTask("morning", alice)
		age(id)
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("evening"), alice))
		vs := list(id)
		require.Len(t, vs, 2)
		require.Equal(t, "evening", vs[0].Description)
		require.Equal(t, "morning", vs[1].Description)
	})

	t.Run("clearing the description is a version", func(t *testing.T) {
		id := addTask("to be cleared", alice)
		age(id)
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content(""), alice))
		vs := list(id)
		require.Len(t, vs, 2)
		require.Equal(t, "", vs[0].Description)
	})

	t.Run("get checks the task, cascade on delete", func(t *testing.T) {
		id := addTask("mine", alice)
		other := addTask("other", alice)
		v := list(id)[0]

		got, err := s.Tasks().GetTaskDescriptionVersion(ctx, id, v.Id)
		require.NoError(t, err)
		require.Equal(t, "mine", got.Description)

		_, err = s.Tasks().GetTaskDescriptionVersion(ctx, other, v.Id)
		require.True(t, errors.Is(err, sql.ErrNoRows), "version of another task: %v", err)

		require.NoError(t, s.Tasks().DeleteTask(ctx, id))
		var n int
		require.NoError(t, testDB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM task_description_version WHERE task_id = ?`, id).Scan(&n))
		require.Zero(t, n)
		require.Len(t, list(other), 1)
	})

	t.Run("restore is its own version and takes no later saves", func(t *testing.T) {
		id := addTask("first", alice)
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("first edited"), alice))
		require.Len(t, list(id), 1) // same session
		restore := content("first")
		restore.DescriptionRestore = true
		// Inside alice's session a restore is still a new row, marked restored.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, restore, alice))
		vs := list(id)
		require.Len(t, vs, 2)
		require.Equal(t, "first", vs[0].Description)
		require.True(t, vs[0].Restored)
		require.False(t, vs[1].Restored)
		require.Equal(t, "first edited", vs[1].Description)
		// The next save in the same minute does not fold into the restore.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("first again"), alice))
		vs = list(id)
		require.Len(t, vs, 3)
		require.Equal(t, "first again", vs[0].Description)
		require.False(t, vs[0].Restored)
		require.Equal(t, "first", vs[1].Description)
		// ...but saves after it coalesce as usual.
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, content("first again, more"), alice))
		require.Len(t, list(id), 3)
		// Restoring the text that is already current writes nothing.
		same := content("first again, more")
		same.DescriptionRestore = true
		require.NoError(t, s.Tasks().UpdateTask(ctx, id, same, alice))
		require.Len(t, list(id), 3)
		got, err := s.Tasks().GetTaskDescriptionVersion(ctx, id, vs[1].Id)
		require.NoError(t, err)
		require.True(t, got.Restored)
	})

	t.Run("backfill adds one version per described task, a re-run adds nothing", func(t *testing.T) {
		raw, err := os.ReadFile("sql/0504_task_description_version.sql")
		require.NoError(t, err)
		up := strings.SplitN(string(raw), "-- +migrate Down", 2)[0]
		start := strings.Index(up, "INSERT INTO task_description_version")
		require.GreaterOrEqual(t, start, 0)
		backfill := strings.TrimSpace(up[start:])
		backfill = strings.TrimSuffix(backfill, ";")

		described := addTask("written before history", alice)
		anonymous := addTask("creator without account", bob)
		blank := addTask("", alice)
		// Pretend these tasks predate the history: drop what AddTask recorded.
		for _, id := range []int{described, anonymous, blank} {
			_, err := testDB.ExecContext(ctx, `DELETE FROM task_description_version WHERE task_id = ?`, id)
			require.NoError(t, err)
		}
		for i := 0; i < 2; i++ {
			_, err := testDB.ExecContext(ctx, backfill)
			require.NoError(t, err)
		}
		vs := list(described)
		require.Len(t, vs, 1)
		require.Equal(t, "written before history", vs[0].Description)
		require.Equal(t, alice, vs[0].Author)
		require.EqualValues(t, aliceID, vs[0].AuthorId.Int32)
		var taskUpdated time.Time
		require.NoError(t, testDB.QueryRowContext(ctx, `SELECT updated_at FROM task WHERE id = ?`, described).Scan(&taskUpdated))
		require.True(t, vs[0].CreatedAt.Equal(taskUpdated) && vs[0].UpdatedAt.Equal(taskUpdated),
			"backfill stamps task.updated_at: %v / %v vs %v", vs[0].CreatedAt, vs[0].UpdatedAt, taskUpdated)

		vs = list(anonymous)
		require.Len(t, vs, 1)
		require.Equal(t, bob, vs[0].Author)
		require.False(t, vs[0].AuthorId.Valid)

		require.Empty(t, list(blank))
	})
}
