package admin

import (
	"database/sql"
	"fmt"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestSetTechCardPieceClothPassesPresenceAndEchoesTheFullList(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().SetTechCardPieceCloth(mock.Anything, mock.MatchedBy(func(in entity.TechCardPieceClothWrite) bool {
		return in.TechCardId == 7 && in.By == "ann" && len(in.Pieces) == 1 &&
			in.Pieces[0].PieceLineKey == "COLLAR" &&
			in.Pieces[0].Layer == (sql.NullInt32{Int32: 0, Valid: true}) &&
			in.Pieces[0].Interlining == entity.TechCardPieceInterliningSoft
	})).Return([]entity.TechCardPieceCloth{
		{TechCardPieceClothInput: entity.TechCardPieceClothInput{PieceLineKey: "COLLAR",
			Layer: sql.NullInt32{Int32: 0, Valid: true}, Interlining: entity.TechCardPieceInterliningSoft}},
		{TechCardPieceClothInput: entity.TechCardPieceClothInput{PieceLineKey: "FRONT",
			Interlining: entity.TechCardPieceInterliningNone}},
	}, nil)

	ctx := authsrv.PutAdminUsername(fullAccessCtx(), "ann")
	resp, err := (&Server{repo: repo}).SetTechCardPieceCloth(ctx, &pb_admin.SetTechCardPieceClothRequest{
		TechCardId: 7,
		Pieces: []*pb_common.TechCardPieceCloth{{
			PieceLineKey: "COLLAR", Layer: proto.Int32(0), Interlining: "soft",
		}},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetPieces(), 2, "the response is the card's full list")
	require.NotNil(t, resp.GetPieces()[0].Layer, "explicit zero remains present")
	require.Zero(t, resp.GetPieces()[0].GetLayer())
	require.Nil(t, resp.GetPieces()[1].Layer, "unset remains absent")
}

func TestSetTechCardPieceClothRefusesBeforeTheStore(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  *pb_common.TechCardPieceCloth
	}{
		{"layer too high", &pb_common.TechCardPieceCloth{PieceLineKey: "COLLAR", Layer: proto.Int32(100)}},
		{"unknown interlining", &pb_common.TechCardPieceCloth{PieceLineKey: "COLLAR", Interlining: "heavy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := mocks.NewMockRepository(t)
			_, err := (&Server{repo: repo}).SetTechCardPieceCloth(fullAccessCtx(), &pb_admin.SetTechCardPieceClothRequest{
				TechCardId: 7, Pieces: []*pb_common.TechCardPieceCloth{tc.row},
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestSetTechCardPieceClothMapsStoreRefusal(t *testing.T) {
	repo := mocks.NewMockRepository(t)
	techCards := mocks.NewMockTechCards(t)
	repo.EXPECT().TechCards().Return(techCards)
	techCards.EXPECT().SetTechCardPieceCloth(mock.Anything, mock.Anything).
		Return(nil, fmt.Errorf("piece cloth: %w", entity.ErrTechCardReleased))
	_, err := (&Server{repo: repo}).SetTechCardPieceCloth(fullAccessCtx(), &pb_admin.SetTechCardPieceClothRequest{
		TechCardId: 7, Pieces: []*pb_common.TechCardPieceCloth{{PieceLineKey: "COLLAR", Interlining: "firm"}},
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestSetTechCardPieceClothRBAC(t *testing.T) {
	want, _, ok := rbac.Lookup(rbac.MethodPrefix + "UpsertTechCardPieceFolds")
	require.True(t, ok)
	got, allowlisted, known := rbac.Lookup(rbac.MethodPrefix + "SetTechCardPieceCloth")
	require.True(t, known)
	require.False(t, allowlisted)
	require.Equal(t, want, got)
	require.Equal(t, entity.AccessWrite, got.Access)
}
