package admin

import (
	"context"
	"log/slog"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func taskEventKindPb(k entity.TaskEventKind) pb_admin.TaskEventKind {
	switch k {
	case entity.TaskEventCreated:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_CREATED
	case entity.TaskEventStatus:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_STATUS
	case entity.TaskEventBoard:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_BOARD
	case entity.TaskEventTitle:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_TITLE
	case entity.TaskEventPriority:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_PRIORITY
	case entity.TaskEventDue:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_DUE
	case entity.TaskEventStart:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_START
	case entity.TaskEventAssigneeAdded:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_ASSIGNEE_ADDED
	case entity.TaskEventAssigneeRemoved:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_ASSIGNEE_REMOVED
	case entity.TaskEventParent:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_PARENT
	case entity.TaskEventLinkAdded:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_LINK_ADDED
	case entity.TaskEventLinkRemoved:
		return pb_admin.TaskEventKind_TASK_EVENT_KIND_LINK_REMOVED
	}
	return 0
}

func taskInboxKindPb(k entity.TaskInboxKind) pb_admin.TaskInboxKind {
	switch k {
	case entity.TaskInboxMention:
		return pb_admin.TaskInboxKind_TASK_INBOX_KIND_MENTION
	case entity.TaskInboxAssigned:
		return pb_admin.TaskInboxKind_TASK_INBOX_KIND_ASSIGNED
	case entity.TaskInboxComment:
		return pb_admin.TaskInboxKind_TASK_INBOX_KIND_COMMENT
	case entity.TaskInboxBlockerDone:
		return pb_admin.TaskInboxKind_TASK_INBOX_KIND_BLOCKER_DONE
	}
	return 0
}

func taskEventRefPb(title, ticker string, valid bool, taskID int32) *pb_admin.TaskEventRef {
	if !valid {
		return nil
	}
	return &pb_admin.TaskEventRef{TaskId: taskID, Ticker: ticker, Title: title}
}

// ListTaskEvents returns a task's change history newest first.
func (s *Server) ListTaskEvents(ctx context.Context, req *pb_admin.ListTaskEventsRequest) (*pb_admin.ListTaskEventsResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	evs, err := s.repo.Tasks().ListTaskEvents(ctx, int(req.TaskId))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list task events", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list task events")
	}
	out := make([]*pb_admin.TaskEvent, 0, len(evs))
	for _, e := range evs {
		out = append(out, &pb_admin.TaskEvent{
			Id:        int32(e.Id),
			Kind:      taskEventKindPb(e.Kind),
			Actor:     e.Actor,
			FromValue: e.FromValue,
			ToValue:   e.ToValue,
			Ref:       taskEventRefPb(e.RefTitle.String, e.RefTicker, e.RefTaskId.Valid, e.RefTaskId.Int32),
			CreatedAt: timestamppb.New(e.CreatedAt),
			UpdatedAt: timestamppb.New(e.UpdatedAt),
		})
	}
	return &pb_admin.ListTaskEventsResponse{Events: out}, nil
}

// ListMyInbox returns the caller's inbox newest first and the unread count.
func (s *Server) ListMyInbox(ctx context.Context, req *pb_admin.ListMyInboxRequest) (*pb_admin.ListMyInboxResponse, error) {
	me := authsrv.GetAdminUsername(ctx)
	if me == "" {
		return &pb_admin.ListMyInboxResponse{}, nil
	}
	items, unread, err := s.repo.Tasks().ListTaskInbox(ctx, me, int(req.GetLimit()))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list inbox", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list inbox")
	}
	out := make([]*pb_admin.TaskInboxItem, 0, len(items))
	for _, it := range items {
		out = append(out, &pb_admin.TaskInboxItem{
			Id:         int32(it.Id),
			Kind:       taskInboxKindPb(it.Kind),
			TaskId:     int32(it.TaskId),
			TaskTicker: it.TaskTicker,
			TaskTitle:  it.TaskTitle,
			Actor:      it.Actor,
			Excerpt:    it.Excerpt,
			CommentId:  it.CommentId.Int32,
			Ref:        taskEventRefPb(it.RefTitle.String, it.RefTicker, it.RefTaskId.Valid, it.RefTaskId.Int32),
			CreatedAt:  timestamppb.New(it.CreatedAt),
			Read:       it.ReadAt.Valid,
		})
	}
	return &pb_admin.ListMyInboxResponse{Items: out, Unread: int32(unread)}, nil
}

// ReadMyInbox marks the caller's inbox lines read: listed ones, one task's, or all.
func (s *Server) ReadMyInbox(ctx context.Context, req *pb_admin.ReadMyInboxRequest) (*pb_admin.ReadMyInboxResponse, error) {
	me := authsrv.GetAdminUsername(ctx)
	if me == "" {
		return &pb_admin.ReadMyInboxResponse{}, nil
	}
	var (
		unread int
		err    error
	)
	if req.TaskId > 0 && !req.All {
		unread, err = s.repo.Tasks().ReadTaskInboxForTask(ctx, me, int(req.TaskId))
	} else {
		unread, err = s.repo.Tasks().ReadTaskInbox(ctx, me, int32sToInts(req.EventIds), int32sToInts(req.MentionIds), req.All)
	}
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read inbox", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't read inbox")
	}
	return &pb_admin.ReadMyInboxResponse{Unread: int32(unread)}, nil
}

func int32sToInts(in []int32) []int {
	out := make([]int, 0, len(in))
	for _, v := range in {
		if v > 0 {
			out = append(out, int(v))
		}
	}
	return out
}
