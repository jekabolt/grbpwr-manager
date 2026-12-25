package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/reviewbuild"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Server) SetReviewBuild(v dependency.ReviewBuild) { s.reviewBuild = v }
func (s *Server) reviewEnabled(ctx context.Context) bool {
	team, ok := tenant.From(ctx)
	return ok && team.ID == tenant.TeamOneID && team.Slug == tenant.TeamOneSlug && s.reviewBuild != nil
}
func reviewError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, entity.ErrReviewDenied):
		return status.Error(codes.PermissionDenied, "check the developer and reviewer accounts")
	case errors.Is(err, entity.ErrReviewConflict):
		return status.Error(codes.FailedPrecondition, "review changed, refresh the task")
	case errors.Is(err, sql.ErrNoRows):
		return status.Error(codes.NotFound, "task not found")
	case errors.Is(err, reviewbuild.ErrInvalid):
		return status.Error(codes.InvalidArgument, reviewbuild.ErrInvalid.Error())
	case errors.Is(err, reviewbuild.ErrUnavailable):
		return status.Error(codes.FailedPrecondition, reviewbuild.ErrUnavailable.Error())
	default:
		slog.ErrorContext(ctx, "task review failed", "err", err.Error())
		return status.Error(codes.Internal, "review failed")
	}
}
func reviewPB(r entity.TaskReview) *pb.TaskReview {
	return &pb.TaskReview{Attempt: int32(r.Attempt), Ticker: r.Ticker, Developer: r.Developer, Reviewer: r.Reviewer, Result: r.Result, Report: r.Report, Feedback: r.Feedback, UpdatedAt: timestamppb.New(r.UpdatedAt)}
}

func (s *Server) SubmitTaskReview(ctx context.Context, in *pb.SubmitTaskReviewRequest) (*pb.SubmitTaskReviewResponse, error) {
	if !s.reviewEnabled(ctx) {
		return nil, status.Error(codes.PermissionDenied, "task reviews disabled")
	}
	actor := authsrv.GetAdminUsername(ctx)
	if actor == "" || strings.EqualFold(actor, in.Reviewer) {
		return nil, reviewError(ctx, entity.ErrReviewDenied)
	}
	for _, value := range []string{in.Summary, in.Steps, in.Expected, in.Reviewer, in.Ticker} {
		if strings.TrimSpace(value) == "" || len(value) > 2000 {
			return nil, status.Error(codes.InvalidArgument, "complete the review details")
		}
	}
	if in.PreviousAttempt < 0 || in.NoCode != (len(in.PullRequests) == 0) || len(in.PullRequests) > 2 {
		return nil, status.Error(codes.InvalidArgument, "give the final PR for each component or explicitly select no code")
	}
	id, err := s.repo.Tasks().GetTaskIdByTicker(ctx, in.Ticker)
	if err != nil {
		return nil, reviewError(ctx, err)
	}
	task, err := s.repo.Tasks().GetTaskById(ctx, id)
	if err != nil {
		return nil, reviewError(ctx, err)
	}
	if task.ArchivedAt.Valid || !slices.Contains(task.Assignees, actor) {
		return nil, reviewError(ctx, entity.ErrReviewDenied)
	}
	r := entity.TaskReview{TaskID: id, Ticker: task.Ticker, Developer: actor, Reviewer: in.Reviewer, Attempt: int(in.PreviousAttempt), Revision: "manual"}
	if !in.NoCode {
		urls := slices.Clone(in.PullRequests)
		slices.Sort(urls)
		r.Revision, err = s.reviewBuild.Verify(ctx, task.Ticker, urls)
		if err != nil {
			return nil, reviewError(ctx, err)
		}
		r.Report = strings.Join(urls, "\n") + "\nhttps://beta.lekalo.studio/grbpwr\n" + r.Revision + "\n\n"
	}
	r.Report += fmt.Sprintf("%s\n\nSteps\n%s\n\nExpected\n%s", in.Summary, in.Steps, in.Expected)
	row, err := s.repo.Tasks().SubmitTaskReview(ctx, r)
	if err != nil {
		return nil, reviewError(ctx, err)
	}
	return &pb.SubmitTaskReviewResponse{Review: reviewPB(*row)}, nil
}

func (s *Server) ListTaskReviews(ctx context.Context, in *pb.ListTaskReviewsRequest) (*pb.ListTaskReviewsResponse, error) {
	if !s.reviewEnabled(ctx) {
		return nil, status.Error(codes.PermissionDenied, "task reviews disabled")
	}
	id := 0
	if in.Ticker != "" {
		var err error
		id, err = s.repo.Tasks().GetTaskIdByTicker(ctx, in.Ticker)
		if err != nil {
			return nil, reviewError(ctx, err)
		}
	}
	rows, err := s.repo.Tasks().ListTaskReviews(ctx, id, int(in.Limit), int(in.Offset))
	if err != nil {
		return nil, reviewError(ctx, err)
	}
	out := &pb.ListTaskReviewsResponse{}
	for _, r := range rows {
		out.Reviews = append(out.Reviews, reviewPB(r))
	}
	return out, nil
}

var qaReply = regexp.MustCompile(`(?s)^/qa (pass|return) ([1-9][0-9]{0,8})(?:\s+(.+))?$`)

func (s *Server) reviewReply(ctx context.Context, c *entity.TaskCommentInsert, actor string) (*pb.AddTaskCommentResponse, error) {
	match := qaReply.FindStringSubmatch(strings.TrimSpace(c.Body))
	if match == nil || (match[1] == "return" && strings.TrimSpace(match[3]) == "") {
		return nil, status.Error(codes.InvalidArgument, "use /qa pass N or /qa return N reason")
	}
	n, _ := strconv.Atoi(match[2])
	result := "returned"
	if match[1] == "pass" {
		result = "passed"
		rows, err := s.repo.Tasks().ListTaskReviews(ctx, c.TaskId, 1, 0)
		if err != nil {
			return nil, reviewError(ctx, err)
		}
		if len(rows) == 0 || rows[0].Reviewer != actor {
			return nil, reviewError(ctx, entity.ErrReviewDenied)
		}
		r := rows[0]
		if r.Attempt != n {
			return nil, reviewError(ctx, entity.ErrReviewConflict)
		}
		if r.Revision != "manual" && r.Result == "pending" {
			var urls []string
			for _, line := range strings.Split(r.Report, "\n") {
				if !strings.HasPrefix(line, "https://github.com/") {
					break
				}
				urls = append(urls, line)
			}
			got, verifyErr := s.reviewBuild.Verify(ctx, r.Ticker, urls)
			if verifyErr != nil {
				return nil, reviewError(ctx, verifyErr)
			}
			if got != r.Revision {
				return nil, reviewError(ctx, entity.ErrReviewConflict)
			}
		}
	}
	id, err := s.repo.Tasks().DecideTaskReview(ctx, c.TaskId, n, actor, result, strings.TrimSpace(match[3]))
	if err != nil {
		return nil, reviewError(ctx, err)
	}
	return &pb.AddTaskCommentResponse{Id: int32(id)}, nil
}
