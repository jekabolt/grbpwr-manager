package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// columnOrder reads one column the way the board renders it: active cards by position.
func columnOrder(ctx context.Context, t *testing.T, boardID int, status entity.TaskStatus) (ids, positions []int) {
	t.Helper()
	rows, err := testDB.QueryContext(ctx, `
		SELECT id, position FROM task
		WHERE board_id = ? AND status = ? AND archived_at IS NULL
		ORDER BY position, id`, boardID, string(status))
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id, pos int
		require.NoError(t, rows.Scan(&id, &pos))
		ids = append(ids, id)
		positions = append(positions, pos)
	}
	require.NoError(t, rows.Err())
	return ids, positions
}

// TestMoveTaskLandsInSlotOnGappedColumn: a column with holes in its positions (a hard-deleted card
// used to leave one) must still take a dropped card at the index it was dropped at, and come out
// gap-free. The old arithmetic shift put the card one slot above the hole's height.
func TestMoveTaskLandsInSlotOnGappedColumn(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	boardID, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("resequence-%d", time.Now().UTC().UnixNano()), "", "test-resequence")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE board_id = ?`, boardID)
		_ = s.Tasks().DeleteTaskBoard(context.Background(), boardID, 0)
	})
	board := entity.TaskBoardRef{Id: boardID}

	add := func(title string, status entity.TaskStatus) int {
		id, err := s.Tasks().AddTask(ctx, &entity.Task{
			TaskInsert: entity.TaskInsert{Title: title, Priority: entity.TaskPriorityUnknown},
			BoardRef:   board,
			Status:     status,
			CreatedBy:  "test-resequence",
		})
		require.NoError(t, err)
		return id
	}
	a, b, c, d := add("a", entity.TaskStatusTodo), add("b", entity.TaskStatusTodo), add("c", entity.TaskStatusTodo), add("d", entity.TaskStatusTodo)
	x, y := add("x", entity.TaskStatusBacklog), add("y", entity.TaskStatusBacklog)

	// Holes as production has them: todo = a0 b1 c3 d5.
	_, err = testDB.ExecContext(ctx, `UPDATE task SET position = CASE id WHEN ? THEN 3 WHEN ? THEN 5 ELSE position END WHERE id IN (?, ?)`, c, d, c, d)
	require.NoError(t, err)

	// Drop x between c and d (index 3 of the column without x).
	require.NoError(t, s.Tasks().MoveTask(ctx, x, board, entity.TaskStatusTodo, 3, "anna"))
	ids, positions := columnOrder(ctx, t, boardID, entity.TaskStatusTodo)
	require.Equal(t, []int{a, b, c, x, d}, ids)
	require.Equal(t, []int{0, 1, 2, 3, 4}, positions)
	ids, positions = columnOrder(ctx, t, boardID, entity.TaskStatusBacklog)
	require.Equal(t, []int{y}, ids)
	require.Equal(t, []int{0}, positions)

	// Same column, downwards: a goes between x and d (index 3 of the column without a).
	require.NoError(t, s.Tasks().MoveTask(ctx, a, board, entity.TaskStatusTodo, 3, "anna"))
	ids, _ = columnOrder(ctx, t, boardID, entity.TaskStatusTodo)
	require.Equal(t, []int{b, c, x, a, d}, ids)

	// Upwards, and past the end clamps.
	require.NoError(t, s.Tasks().MoveTask(ctx, d, board, entity.TaskStatusTodo, 0, "anna"))
	require.NoError(t, s.Tasks().MoveTask(ctx, y, board, entity.TaskStatusTodo, 99, "anna"))
	ids, positions = columnOrder(ctx, t, boardID, entity.TaskStatusTodo)
	require.Equal(t, []int{d, b, c, x, a, y}, ids)
	require.Equal(t, []int{0, 1, 2, 3, 4, 5}, positions)

	// A hard delete closes its gap.
	require.NoError(t, s.Tasks().DeleteTask(ctx, c))
	ids, positions = columnOrder(ctx, t, boardID, entity.TaskStatusTodo)
	require.Equal(t, []int{d, b, x, a, y}, ids)
	require.Equal(t, []int{0, 1, 2, 3, 4}, positions)
}
