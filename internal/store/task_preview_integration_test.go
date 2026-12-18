package store

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestTaskPreviewByTickerAndId(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	due := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	id, err := s.Tasks().AddTask(ctx, &entity.Task{
		TaskInsert: entity.TaskInsert{
			Title:    "lining pattern for coat 4807",
			Priority: entity.TaskPriorityUnknown,
			DueDate:  sql.NullTime{Time: due, Valid: true},
		},
		BoardRef:  entity.TaskBoardRef{Id: 2},
		Status:    entity.TaskStatusInProgress,
		CreatedBy: "task-preview-test",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE id = ?`, id)
	})
	full, err := s.Tasks().GetTaskById(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, full.Ticker)

	for _, ref := range []string{full.Ticker, " " + full.Ticker + " ", strconv.Itoa(id)} {
		p, err := s.Tasks().GetTaskPreview(ctx, ref)
		require.NoError(t, err, ref)
		require.Equal(t, full.Ticker, p.Ticker)
		require.Equal(t, "lining pattern for coat 4807", p.Title)
		require.Equal(t, "design", p.BoardName)
		require.Equal(t, entity.TaskStatusInProgress, p.Status)
		require.True(t, p.DueDate.Valid)
		require.Equal(t, due, p.DueDate.Time.UTC())
	}

	for _, ref := range []string{"", "0", "-1", "NOPE-1", "DES-999999999", "999999999", "x"} {
		_, err := s.Tasks().GetTaskPreview(ctx, ref)
		require.ErrorIs(t, err, sql.ErrNoRows, ref)
	}
}
