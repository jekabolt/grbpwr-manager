package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestTaskFolders — folders attached to a card (0503): SetTaskFolders replaces the list in order,
// drops duplicates, UpdateTask (full content replace) leaves folders and media alone, deleting the
// folder drops the link, and a missing task / folder fail the way the handler maps them.
func TestTaskFolders(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	taskID := addRelationsTask(ctx, t, s, "task folders", nil)
	newFolder := func(name string) int {
		f, err := s.Library().CreateFolder(ctx, 0, name+"-"+time.Now().Format("150405.000000"), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM library_folder WHERE id = ?`, f.Id) })
		return f.Id
	}
	a, b, c := newFolder("a"), newFolder("b"), newFolder("c")

	require.NoError(t, s.Tasks().SetTaskFolders(ctx, taskID, []int{b, a, b, 0}))
	got, err := s.Tasks().GetTaskById(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, []int{b, a}, got.FolderIds)

	// A content save sends no folders: they must survive it.
	got.TaskInsert.Title = "task folders renamed"
	require.NoError(t, s.Tasks().UpdateTask(ctx, taskID, &got.TaskInsert, "test-editor"))
	got, err = s.Tasks().GetTaskById(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, []int{b, a}, got.FolderIds)

	require.NoError(t, s.Tasks().SetTaskFolders(ctx, taskID, []int{c}))
	got, err = s.Tasks().GetTaskById(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, []int{c}, got.FolderIds)

	require.NoError(t, s.Library().DeleteFolder(ctx, c))
	got, err = s.Tasks().GetTaskById(ctx, taskID)
	require.NoError(t, err)
	require.Empty(t, got.FolderIds)

	require.NoError(t, s.Tasks().SetTaskFolders(ctx, taskID, nil))

	err = s.Tasks().SetTaskFolders(ctx, 0x7fffffff, []int{a})
	require.True(t, errors.Is(err, sql.ErrNoRows), "missing task: %v", err)

	err = s.Tasks().SetTaskFolders(ctx, taskID, []int{0x7ffffffe})
	require.Error(t, err)
	require.True(t, s.IsErrForeignKeyViolation(err), "missing folder: %v", err)
}
