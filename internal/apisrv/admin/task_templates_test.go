package admin

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestSaveTaskTemplateValidates(t *testing.T) {
	srv := &Server{repo: mocks.NewMockRepository(t)}
	for _, req := range []*pb_admin.SaveTaskTemplateRequest{
		{TaskId: 0, Name: "x"},
		{TaskId: 1, Name: "   "},
		{TaskId: 1, Name: strings.Repeat("я", entity.TaskTemplateNameMax+1)},
	} {
		_, err := srv.SaveTaskTemplate(context.Background(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err), req.String())
	}
}

func TestSaveTaskTemplateMapsStoreErrors(t *testing.T) {
	for err, code := range map[error]codes.Code{
		sql.ErrNoRows:                codes.NotFound,
		entity.ErrTaskTemplateEmpty:  codes.FailedPrecondition,
		entity.ErrTaskTemplateTooBig: codes.FailedPrecondition,
		fmt.Errorf("boom"):           codes.Internal,
	} {
		repo := mocks.NewMockRepository(t)
		tasks := mocks.NewMockTasks(t)
		repo.EXPECT().Tasks().Return(tasks)
		tasks.EXPECT().SaveTaskTemplate(mock.Anything, 5, "shoot", mock.Anything).Return(nil, false, fmt.Errorf("wrap: %w", err))
		_, got := (&Server{repo: repo}).SaveTaskTemplate(context.Background(), &pb_admin.SaveTaskTemplateRequest{TaskId: 5, Name: " shoot "})
		require.Equal(t, code, status.Code(got), err.Error())
	}
}

func TestCreateTaskFromTemplatePassesDayStatusAndTitle(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	tasks := mocks.NewMockTasks(t)
	repo.EXPECT().Tasks().Return(tasks)
	day := time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)
	tasks.EXPECT().CreateTaskFromTemplate(mock.Anything, mock.MatchedBy(func(c entity.TaskTemplateCopy) bool {
		return c.TemplateId == 3 && c.Board.Id == 7 && c.Status == entity.TaskStatusBacklog &&
			c.StartDay.Equal(day) && c.Title == "jacket"
	})).Return([]int{40, 41, 42}, nil)

	res, err := (&Server{repo: repo}).CreateTaskFromTemplate(context.Background(), &pb_admin.CreateTaskFromTemplateRequest{
		TemplateId: 3, BoardId: 7, Status: pb_common.TaskStatus_TASK_STATUS_BACKLOG,
		StartDay: timestamppb.New(day), Title: "jacket",
	})
	require.NoError(t, err)
	require.Equal(t, int32(40), res.Id)
	require.Equal(t, int32(3), res.TaskCount)
}

func TestCreateTaskFromTemplateDefaultsAndErrors(t *testing.T) {
	srv := &Server{repo: mocks.NewMockRepository(t)}
	_, err := srv.CreateTaskFromTemplate(context.Background(), &pb_admin.CreateTaskFromTemplateRequest{TemplateId: 1})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = srv.CreateTaskFromTemplate(context.Background(), &pb_admin.CreateTaskFromTemplateRequest{BoardId: 1})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	for storeErr, code := range map[error]codes.Code{
		sql.ErrNoRows:               codes.NotFound,
		entity.ErrTaskBoardNotFound: codes.InvalidArgument,
	} {
		repo := mocks.NewMockRepository(t)
		tasks := mocks.NewMockTasks(t)
		repo.EXPECT().Tasks().Return(tasks)
		tasks.EXPECT().CreateTaskFromTemplate(mock.Anything, mock.MatchedBy(func(c entity.TaskTemplateCopy) bool {
			return c.Status == entity.TaskStatusTodo && time.Since(c.StartDay) < time.Minute
		})).Return(nil, fmt.Errorf("wrap: %w", storeErr))
		_, err := (&Server{repo: repo}).CreateTaskFromTemplate(context.Background(), &pb_admin.CreateTaskFromTemplateRequest{TemplateId: 1, BoardId: 2})
		require.Equal(t, code, status.Code(err))
	}
}

func TestDeleteTaskTemplateNotFound(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	tasks := mocks.NewMockTasks(t)
	repo.EXPECT().Tasks().Return(tasks)
	tasks.EXPECT().DeleteTaskTemplate(mock.Anything, 9).Return(sql.ErrNoRows)
	_, err := (&Server{repo: repo}).DeleteTaskTemplate(context.Background(), &pb_admin.DeleteTaskTemplateRequest{Id: 9})
	require.Equal(t, codes.NotFound, status.Code(err))
}
