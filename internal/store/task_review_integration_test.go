package store

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestTaskReviewHandoff(t *testing.T) {
	taskRelationsGuard(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)
	dev, qa, other := eventPeople(ctx, t)
	tasks := s.Tasks()
	id := addRelationsTask(ctx, t, s, "handoff", []string{dev})
	task, err := tasks.GetTaskById(ctx, id)
	require.NoError(t, err)
	input := entity.TaskReview{TaskID: id, Ticker: task.Ticker, Developer: dev, Reviewer: qa, Report: "test filter", Revision: "api@first,web@first"}
	_, err = tasks.SubmitTaskReview(ctx, input)
	require.ErrorIs(t, err, entity.ErrReviewDenied)
	_, err = testDB.ExecContext(ctx, `INSERT INTO admin_permission (admin_id,section,access) SELECT id,'tasks','write' FROM admins WHERE username=?`, qa)
	require.NoError(t, err)
	wrong := input
	wrong.Developer = other
	_, err = tasks.SubmitTaskReview(ctx, wrong)
	require.ErrorIs(t, err, entity.ErrReviewDenied)
	for i := 0; i < 2; i++ {
		r, e := tasks.SubmitTaskReview(ctx, input)
		require.NoError(t, e)
		require.Equal(t, 1, r.Attempt)
	}
	_, n, err := tasks.ListTaskInbox(ctx, qa, 10)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, err = tasks.DecideTaskReview(ctx, id, 1, other, "passed", "")
	require.ErrorIs(t, err, entity.ErrReviewDenied)
	_, err = tasks.DecideTaskReview(ctx, id, 1, qa, "returned", "")
	require.ErrorIs(t, err, entity.ErrReviewConflict)
	for i := 0; i < 2; i++ {
		_, err = tasks.DecideTaskReview(ctx, id, 1, qa, "returned", "stale filter")
		require.NoError(t, err)
	}
	task, err = tasks.GetTaskById(ctx, id)
	require.NoError(t, err)
	require.Equal(t, entity.TaskStatusInProgress, task.Status)
	require.Equal(t, []string{dev}, task.Assignees)
	input.Attempt = 1
	_, err = tasks.SubmitTaskReview(ctx, input)
	require.ErrorIs(t, err, entity.ErrReviewConflict)
	for _, invalid := range []string{"manual", "web@first", "api@second"} {
		input.Revision = invalid
		_, err = tasks.SubmitTaskReview(ctx, input)
		require.ErrorIs(t, err, entity.ErrReviewConflict)
	}
	input.Revision = "api@second,web@first"
	_, err = tasks.SubmitTaskReview(ctx, input)
	require.NoError(t, err)
	_, err = tasks.DecideTaskReview(ctx, id, 1, qa, "passed", "")
	require.ErrorIs(t, err, entity.ErrReviewConflict)
	_, err = tasks.DecideTaskReview(ctx, id, 2, qa, "passed", "")
	require.NoError(t, err)
	rows, err := tasks.ListTaskReviews(ctx, id, 100, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "passed", rows[0].Result)
	comments, err := tasks.ListTaskComments(ctx, id)
	require.NoError(t, err)
	require.Len(t, comments, 4)
	task, err = tasks.GetTaskById(ctx, id)
	require.NoError(t, err)
	require.Equal(t, entity.TaskStatusReview, task.Status)
	board, err := tasks.AddTaskBoard(ctx, "qa-"+dev, "", dev)
	require.NoError(t, err)
	require.NoError(t, tasks.MoveTask(ctx, id, entity.TaskBoardRef{Id: board}, entity.TaskStatusReview, 0, dev))
	rows, err = tasks.ListTaskReviews(ctx, id, 1, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "superseded", rows[0].Result)
}
