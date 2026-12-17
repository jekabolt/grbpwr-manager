package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func addTickerTask(ctx context.Context, t *testing.T, s *MYSQLStore, title string, boardID int) int {
	t.Helper()
	id, err := s.Tasks().AddTask(ctx, &entity.Task{
		TaskInsert: entity.TaskInsert{Title: title, Priority: entity.TaskPriorityUnknown},
		BoardRef:   entity.TaskBoardRef{Id: boardID},
		Status:     entity.TaskStatusTodo,
		CreatedBy:  "task-ticker-test",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE id = ?`, id)
	})
	return id
}

func TestTaskTickersNumberPerBoardMoveAndSearch(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	// Seeded boards carry the fixed keys of 0501.
	boards, err := s.Tasks().ListTaskBoards(ctx)
	require.NoError(t, err)
	seeded := map[int]string{}
	for _, b := range boards {
		seeded[b.Id] = b.Ticker.String
	}
	require.Equal(t, "DEV", seeded[1])
	require.Equal(t, "CNT", seeded[6])

	suffix := time.Now().UTC().UnixNano()
	a, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("лекало фичи-%d", suffix), "", "task-ticker-test")
	require.NoError(t, err)
	b, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("лекало фичи-%d-2", suffix), "", "task-ticker-test")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE board_id IN (?, ?)`, a, b)
		_ = s.Tasks().DeleteTaskBoard(context.Background(), a, 0)
		_ = s.Tasks().DeleteTaskBoard(context.Background(), b, 0)
	})
	ba, err := s.Tasks().GetTaskBoardById(ctx, a)
	require.NoError(t, err)
	bb, err := s.Tasks().GetTaskBoardById(ctx, b)
	require.NoError(t, err)
	require.Regexp(t, `^LEKF[0-9]*$`, ba.Ticker.String)
	require.Regexp(t, `^LEKF[0-9]*$`, bb.Ticker.String)
	require.NotEqual(t, ba.Ticker.String, bb.Ticker.String)
	keyA, keyB := ba.Ticker.String, bb.Ticker.String

	// A ticker given on create is kept; one another board has is refused.
	given := fmt.Sprintf("Z%d", suffix%1000000)
	c, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("given-%d", suffix), given, "task-ticker-test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Tasks().DeleteTaskBoard(context.Background(), c, 0) })
	bc, err := s.Tasks().GetTaskBoardById(ctx, c)
	require.NoError(t, err)
	require.Equal(t, given, bc.Ticker.String)
	_, err = s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("given-%d-2", suffix), keyA, "task-ticker-test")
	require.ErrorIs(t, err, entity.ErrTaskBoardTickerTaken)

	t1 := addTickerTask(ctx, t, s, "ticker one", a)
	t2 := addTickerTask(ctx, t, s, "ticker two", a)
	t3 := addTickerTask(ctx, t, s, "ticker three", b)

	get := func(id int) *entity.Task {
		task, err := s.Tasks().GetTaskById(ctx, id)
		require.NoError(t, err)
		return task
	}
	require.Equal(t, keyA+"-1", get(t1).Ticker)
	require.Equal(t, keyA+"-2", get(t2).Ticker)
	require.Equal(t, keyB+"-1", get(t3).Ticker)

	// An older binary's insert (no number) is numbered before the next task of its board.
	res, err := testDB.ExecContext(ctx,
		`INSERT INTO task (title, board, board_id, status, position, created_by) VALUES ('legacy', ?, ?, 'todo', 99, 'task-ticker-test')`,
		fmt.Sprintf("custom-%d", a), a)
	require.NoError(t, err)
	legacyID64, err := res.LastInsertId()
	require.NoError(t, err)
	legacyID := int(legacyID64)
	t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE id = ?`, legacyID) })
	// The next read numbers it.
	require.Equal(t, keyA+"-3", get(legacyID).Ticker)
	t4 := addTickerTask(ctx, t, s, "ticker four", a)
	require.Equal(t, keyA+"-3", get(legacyID).Ticker)
	require.Equal(t, keyA+"-4", get(t4).Ticker)

	// A move to another board takes that board's next number; the same board keeps it.
	require.NoError(t, s.Tasks().MoveTask(ctx, t2, entity.TaskBoardRef{Id: a}, entity.TaskStatusInProgress, 0, "task-ticker-test"))
	require.Equal(t, keyA+"-2", get(t2).Ticker)
	require.NoError(t, s.Tasks().MoveTask(ctx, t2, entity.TaskBoardRef{Id: b}, entity.TaskStatusTodo, 0, "task-ticker-test"))
	require.Equal(t, keyB+"-2", get(t2).Ticker)

	// Search by ticker, case-insensitive, across all boards.
	found, _, err := s.Tasks().ListTasks(ctx, entity.TaskListFilter{Query: " " + keyA + "-4 "})
	require.NoError(t, err)
	require.Contains(t, taskIDs(found), t4)
	for _, f := range found {
		if f.Id == t4 {
			require.Equal(t, "ticker", f.Match.Field)
			require.Equal(t, keyA+"-4", f.Ticker)
		}
	}
	// Bare digits are a board number (and also a record id, which on a fresh database can be one of
	// these tasks): keyA-4 is among the hits.
	found, _, err = s.Tasks().ListTasks(ctx, entity.TaskListFilter{Query: "4", BoardId: a})
	require.NoError(t, err)
	require.Contains(t, taskIDs(found), t4)

	// An older binary's cross-board move keeps the old number, here colliding with keyA-1: the next
	// task created on the board heals it (the lower id keeps the number).
	_, err = testDB.ExecContext(ctx, `UPDATE task SET board_id = ?, board = ? WHERE id = ?`, a, fmt.Sprintf("custom-%d", a), t3)
	require.NoError(t, err)
	require.Equal(t, keyA+"-1", get(t3).Ticker)
	t5 := addTickerTask(ctx, t, s, "ticker five", a)
	require.Equal(t, keyA+"-1", get(t1).Ticker)
	require.Equal(t, keyA+"-5", get(t3).Ticker)
	require.Equal(t, keyA+"-6", get(t5).Ticker)

	// A renamed ticker relabels the board's tasks; numbers stay.
	newKey := fmt.Sprintf("Q%d", suffix%1000000)
	require.NoError(t, s.Tasks().SetTaskBoardTicker(ctx, a, newKey))
	require.Equal(t, newKey+"-4", get(t4).Ticker)
	err = s.Tasks().SetTaskBoardTicker(ctx, b, newKey)
	require.Error(t, err)
	require.True(t, s.IsErrUniqueViolation(err))

	// A link opens by ticker, any case; the key from before the rename still opens the same task.
	byTicker := func(ref string) int {
		id, err := s.Tasks().GetTaskIdByTicker(ctx, ref)
		if errors.Is(err, sql.ErrNoRows) {
			return 0
		}
		require.NoError(t, err)
		return id
	}
	require.Equal(t, t4, byTicker(newKey+"-4"))
	require.Equal(t, t4, byTicker(strings.ToLower(keyA)+"-4"))
	require.Equal(t, 0, byTicker(newKey+"-999"))
	require.Equal(t, 0, byTicker("not a ticker"))

	// Deleting a board renumbers its tasks onto the target, in their old number order.
	require.NoError(t, s.Tasks().DeleteTaskBoard(ctx, a, b))
	require.Equal(t, keyB+"-3", get(t1).Ticker)
	require.Equal(t, keyB+"-4", get(legacyID).Ticker)
	require.Equal(t, keyB+"-5", get(t4).Ticker)
	require.Equal(t, keyB+"-6", get(t3).Ticker)
	require.Equal(t, keyB+"-7", get(t5).Ticker)
}
