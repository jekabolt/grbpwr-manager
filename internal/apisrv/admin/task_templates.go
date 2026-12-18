package admin

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func taskTemplateToPb(t entity.TaskTemplateSummary) *pb_admin.TaskTemplate {
	return &pb_admin.TaskTemplate{
		Id:             int32(t.Id),
		Name:           t.Name,
		Title:          t.Title,
		TaskCount:      int32(t.TaskCount),
		ChecklistCount: int32(t.ChecklistCount),
		Assignees:      t.Assignees,
		CreatedBy:      t.CreatedBy,
		CreatedAt:      timestamppb.New(t.CreatedAt),
		UpdatedAt:      timestamppb.New(t.UpdatedAt),
		SpanDays:       int32(t.SpanDays),
	}
}

// ListTaskTemplates returns every task template by name.
func (s *Server) ListTaskTemplates(ctx context.Context, _ *pb_admin.ListTaskTemplatesRequest) (*pb_admin.ListTaskTemplatesResponse, error) {
	ts, err := s.repo.Tasks().ListTaskTemplates(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list task templates", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list task templates")
	}
	out := make([]*pb_admin.TaskTemplate, 0, len(ts))
	for _, t := range ts {
		out = append(out, taskTemplateToPb(t))
	}
	return &pb_admin.ListTaskTemplatesResponse{Templates: out}, nil
}

// SaveTaskTemplate saves a task's tree as a template; an existing name is replaced.
func (s *Server) SaveTaskTemplate(ctx context.Context, req *pb_admin.SaveTaskTemplateRequest) (*pb_admin.SaveTaskTemplateResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "template name is required")
	}
	if utf8.RuneCountInString(name) > entity.TaskTemplateNameMax {
		return nil, status.Errorf(codes.InvalidArgument, "template name is longer than %d characters", entity.TaskTemplateNameMax)
	}
	t, replaced, err := s.repo.Tasks().SaveTaskTemplate(ctx, int(req.TaskId), name, authsrv.GetAdminUsername(ctx))
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, status.Error(codes.NotFound, "task not found")
		case errors.Is(err, entity.ErrTaskTemplateEmpty):
			return nil, status.Error(codes.FailedPrecondition, "an archived task can't be a template")
		case errors.Is(err, entity.ErrTaskTemplateTooBig):
			return nil, status.Errorf(codes.FailedPrecondition, "a template holds at most %d tasks, %d levels deep",
				entity.TaskTemplateMaxNodes, entity.TaskTemplateMaxDepth)
		}
		slog.Default().ErrorContext(ctx, "can't save task template", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't save task template")
	}
	return &pb_admin.SaveTaskTemplateResponse{Template: taskTemplateToPb(*t), Replaced: replaced}, nil
}

// DeleteTaskTemplate deletes a template; tasks made from it stay.
func (s *Server) DeleteTaskTemplate(ctx context.Context, req *pb_admin.DeleteTaskTemplateRequest) (*pb_admin.DeleteTaskTemplateResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "template id is required")
	}
	if err := s.repo.Tasks().DeleteTaskTemplate(ctx, int(req.Id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "template not found")
		}
		slog.Default().ErrorContext(ctx, "can't delete task template", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete task template")
	}
	return &pb_admin.DeleteTaskTemplateResponse{}, nil
}

// CreateTaskFromTemplate copies a template's tree onto a board.
func (s *Server) CreateTaskFromTemplate(ctx context.Context, req *pb_admin.CreateTaskFromTemplateRequest) (*pb_admin.CreateTaskFromTemplateResponse, error) {
	if req.TemplateId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "template id is required")
	}
	if req.BoardId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task board is required")
	}
	st := entity.TaskStatusTodo
	if req.Status != pb_common.TaskStatus_TASK_STATUS_UNKNOWN {
		v, err := dto.ConvertPbTaskStatusToEntity(req.Status)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		st = v
	}
	day := time.Now()
	if req.StartDay != nil {
		if err := req.StartDay.CheckValid(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "start_day: %v", err)
		}
		day = req.StartDay.AsTime()
	}
	ids, err := s.repo.Tasks().CreateTaskFromTemplate(ctx, entity.TaskTemplateCopy{
		TemplateId: int(req.TemplateId),
		Board:      entity.TaskBoardRef{Id: int(req.BoardId)},
		Status:     st,
		StartDay:   day,
		Title:      req.Title,
		CreatedBy:  authsrv.GetAdminUsername(ctx),
	})
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, status.Error(codes.NotFound, "template not found")
		case errors.Is(err, entity.ErrTaskBoardNotFound):
			return nil, status.Error(codes.InvalidArgument, "task board does not exist")
		}
		slog.Default().ErrorContext(ctx, "can't create tasks from template", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't create tasks from template")
	}
	return &pb_admin.CreateTaskFromTemplateResponse{Id: int32(ids[0]), TaskCount: int32(len(ids))}, nil
}
