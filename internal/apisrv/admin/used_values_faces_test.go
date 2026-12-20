package admin

import (
	"context"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	pb_frontend "github.com/jekabolt/grbpwr-manager/proto/gen/frontend"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func runLinesResponse() *pb_admin.GetProductionRunResponse {
	return &pb_admin.GetProductionRunResponse{Run: &pb_common.ProductionRun{Run: &pb_common.ProductionRunInsert{
		Lines: []*pb_common.ProductionRunLine{{ProductId: 7}},
	}}}
}

// A storefront (or any non-admin) response goes through untouched: same pointer, no store call — the
// mock repository carries no expectations, so any Dictionary() call fails the test.
func TestColorwayFacesUnarySkipsNonAdminMethods(t *testing.T) {
	s := &Server{repo: mocks.NewMockRepository(t)}
	icpt := s.ColorwayFacesUnary()
	for _, c := range []struct {
		method string
		resp   any
	}{
		{"/frontend.FrontendService/GetColorway", &pb_frontend.GetColorwayResponse{Colorway: &pb_frontend.StorefrontColorway{BaseSku: "SKU-1"}}},
		// Even a message that would carry a face is left alone off the admin service.
		{"/frontend.FrontendService/GetHero", runLinesResponse()},
		{"/auth.AuthService/Login", runLinesResponse()},
	} {
		got, err := icpt(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: c.method},
			func(context.Context, any) (any, error) { return c.resp, nil })
		require.NoError(t, err)
		require.Same(t, c.resp, got, c.method)
	}
}

func TestColorwayFacesUnaryFillsAdminRunLinesOnAClone(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	dict := mocks.NewMockDictionary(t)
	repo.EXPECT().Dictionary().Return(dict)
	dict.EXPECT().ColorwayFacesByID(mock.Anything, []int{7}).
		Return(map[int]entity.ColorwayFace{7: {DisplayName: "jet black", MainHex: "#101010"}}, nil)
	shared := runLinesResponse()
	got, err := (&Server{repo: repo}).ColorwayFacesUnary()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/admin.AdminService/GetProductionRun"},
		func(context.Context, any) (any, error) { return shared, nil })
	require.NoError(t, err)
	line := got.(*pb_admin.GetProductionRunResponse).Run.Run.Lines[0]
	require.Equal(t, "jet black", line.ColorwayDisplayName)
	require.Equal(t, "#101010", line.ColorwayMainHex)
	require.Empty(t, shared.Run.Run.Lines[0].ColorwayDisplayName, "the handler's (possibly cached) message is never mutated")
}
