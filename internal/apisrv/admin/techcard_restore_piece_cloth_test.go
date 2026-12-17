package admin

import (
	"database/sql"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestRestorePieceClothDistinguishesAbsentEmptyAndExplicitZero(t *testing.T) {
	frozen := &pb_common.TechCard{PieceCloth: []*pb_common.TechCardPieceCloth{{
		PieceLineKey: "COLLAR", Layer: proto.Int32(0), Interlining: "soft",
	}}}
	rows, err := restorePieceClothFromSnapshot(`{"pieceCloth":[{}]}`, 7, frozen, "ann")
	require.NoError(t, err)
	require.NotNil(t, rows)
	require.Equal(t, []entity.TechCardPieceClothInput{{
		PieceLineKey: "COLLAR", Layer: sql.NullInt32{Int32: 0, Valid: true},
		Interlining: entity.TechCardPieceInterliningSoft,
	}}, *rows)

	absent, err := restorePieceClothFromSnapshot(`{}`, 7, &pb_common.TechCard{}, "ann")
	require.NoError(t, err)
	require.Nil(t, absent, "an old snapshot leaves today's rows alone")

	empty, err := restorePieceClothFromSnapshot(`{"pieceCloth":[]}`, 7, &pb_common.TechCard{}, "ann")
	require.NoError(t, err)
	require.NotNil(t, empty, "a new snapshot with no rows clears today's rows")
	require.Empty(t, *empty)
}

func TestRestorePieceClothRefusesAnInvalidSnapshotRow(t *testing.T) {
	frozen := &pb_common.TechCard{PieceCloth: []*pb_common.TechCardPieceCloth{{
		PieceLineKey: "COLLAR", Layer: proto.Int32(100),
	}}}
	_, err := restorePieceClothFromSnapshot(`{"pieceCloth":[{}]}`, 7, frozen, "ann")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestMarshalTechCardSnapshotNamesAnEmptyPieceClothList(t *testing.T) {
	raw, err := marshalTechCardPbSnapshot(&pb_common.TechCard{TechCard: &pb_common.TechCardInsert{}})
	require.NoError(t, err)
	require.Contains(t, raw, `"pieceCloth":[]`)
}
