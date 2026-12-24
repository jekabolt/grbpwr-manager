package admin

import (
	"context"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/reviewbuild"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	pb "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type buildFixture struct{ err error }

func (f buildFixture) Verify(context.Context, string, []string) (string, error) {
	return "web@sample", f.err
}

func TestReviewPilotBoundary(t *testing.T) {
	ctx := authsrv.PutAdminUsername(t.Context(), "dev")
	s := &Server{}
	s.SetReviewBuild(buildFixture{})
	for _, c := range []context.Context{ctx, tenant.With(ctx, tenant.Team{ID: 99, Slug: "different"})} {
		_, err := s.ListTaskReviews(c, &pb.ListTaskReviewsRequest{})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	c := tenant.With(ctx, tenant.TeamOne("test"))
	_, err := (&Server{}).SubmitTaskReview(c, &pb.SubmitTaskReviewRequest{})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = s.SubmitTaskReview(c, &pb.SubmitTaskReviewRequest{Reviewer: "dev"})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = s.reviewReply(c, &entity.TaskCommentInsert{Body: "/qa return 1"}, "qa")
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestReviewWaitsForDeployment(t *testing.T) {
	ctx := tenant.With(authsrv.PutAdminUsername(t.Context(), "dev"), tenant.TeamOne("test"))
	repo := mocks.NewMockRepository(t)
	tasks := mocks.NewMockTasks(t)
	repo.EXPECT().Tasks().Return(tasks)
	tasks.EXPECT().GetTaskIdByTicker(mock.Anything, "A-1").Return(3, nil)
	tasks.EXPECT().GetTaskById(mock.Anything, 3).Return(&entity.Task{Ticker: "A-1", TaskInsert: entity.TaskInsert{Assignees: []string{"dev"}}}, nil)
	in := &pb.SubmitTaskReviewRequest{Ticker: "A-1", Reviewer: "qa", Steps: "open", Expected: "visible", Summary: "test", PullRequests: []string{"https://github.com/jekabolt/grbpwr-manager/pull/42"}}
	s := &Server{repo: repo, reviewBuild: buildFixture{reviewbuild.ErrUnavailable}}
	_, err := s.SubmitTaskReview(ctx, in)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	tasks.AssertNotCalled(t, "SubmitTaskReview", mock.Anything, mock.Anything)
	s.SetReviewBuild(buildFixture{})
	tasks.EXPECT().SubmitTaskReview(mock.Anything, mock.MatchedBy(func(r entity.TaskReview) bool {
		return r.TaskID == 3 && r.Revision == "web@sample" && r.Developer == "dev"
	})).Return(&entity.TaskReview{Attempt: 1}, nil).Once()
	out, err := s.SubmitTaskReview(ctx, in)
	require.NoError(t, err)
	require.EqualValues(t, 1, out.Review.Attempt)
}
