package httpapi

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	"github.com/jekabolt/grbpwr-manager/internal/apisrv/admin"
)

// teams-guard lane 3: whatever status a handler wrapped the cap's refusal in, the caller sees one.
func TestAICapUnary(t *testing.T) {
	run := func(err error) error {
		_, got := aiCapUnary()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/x/Y"},
			func(context.Context, any) (any, error) { return nil, err })
		return got
	}
	got := run(status.Errorf(codes.Internal, "design board label: %v", fmt.Errorf("x: %w", aiprov.ErrSpendCapReached)))
	require.Equal(t, codes.ResourceExhausted, status.Code(got))
	require.Equal(t, admin.AICapRefusal, status.Convert(got).Message())

	got = run(status.Errorf(codes.Internal, "%v", aiprov.ErrSpendUnrecorded))
	require.Equal(t, codes.Unavailable, status.Code(got))

	other := status.Error(codes.NotFound, "nope")
	require.Equal(t, other, run(other), "any other error passes as it is")
	require.NoError(t, run(nil))
	require.Equal(t, codes.Internal, status.Code(run(status.Error(codes.Internal, errors.New("boom").Error()))))
}
