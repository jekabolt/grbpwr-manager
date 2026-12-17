package admin

import (
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/techcardarchive"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func resolveArchivePieceCloth(rows ...*pb_common.TechCardPieceCloth) *tcimpResolver {
	insert := &pb_common.TechCardInsert{Pieces: []*pb_common.TechCardPiece{{LineKey: archFlap}, {LineKey: archCuff}}}
	r := &tcimpResolver{out: &resolvedTechCardImport{
		Counters: techcardarchive.NewCounters(), Insert: insert,
		Card: &pb_common.TechCard{TechCard: insert, PieceCloth: rows},
	}, holeSeen: map[string]bool{}}
	r.resolvePieceCloth()
	return r
}

func TestResolvePieceClothKeepsPresenceAndDictionaryValues(t *testing.T) {
	r := resolveArchivePieceCloth(
		&pb_common.TechCardPieceCloth{PieceLineKey: archFlap, Layer: proto.Int32(0)},
		&pb_common.TechCardPieceCloth{PieceLineKey: archCuff, Interlining: "soft"},
	)
	require.Len(t, r.out.PieceClothPlan, 2)
	require.Equal(t, int32(0), r.out.PieceClothPlan[0].Layer.Int32)
	require.True(t, r.out.PieceClothPlan[0].Layer.Valid)
	require.Equal(t, entity.TechCardPieceInterliningSoft, r.out.PieceClothPlan[1].Interlining)
	require.Equal(t, 2, r.out.Counters[techcardarchive.EntityPieceCloth].Imported)
	require.Zero(t, r.out.Counters[techcardarchive.EntityPieceCloth].Skipped)
}

func TestResolvePieceClothSkipsBadIndependentRows(t *testing.T) {
	r := resolveArchivePieceCloth(
		&pb_common.TechCardPieceCloth{PieceLineKey: archFlap, Interlining: "none"},
		&pb_common.TechCardPieceCloth{PieceLineKey: archFlap, Interlining: "firm"},
		&pb_common.TechCardPieceCloth{PieceLineKey: "01JRSTGONE0000000000000000", Interlining: "firm"},
		&pb_common.TechCardPieceCloth{PieceLineKey: archCuff, Layer: proto.Int32(100)},
		&pb_common.TechCardPieceCloth{PieceLineKey: archCuff},
	)
	require.Len(t, r.out.PieceClothPlan, 1)
	require.Equal(t, 1, r.out.Counters[techcardarchive.EntityPieceCloth].Imported)
	require.Equal(t, 4, r.out.Counters[techcardarchive.EntityPieceCloth].Skipped)
	require.Len(t, r.out.Holes, 3, "the report deduplicates failures with the same piece ref and reason")
	for _, hole := range r.out.Holes {
		require.Equal(t, techcardarchive.EntityPieceCloth, hole.Entity)
		require.Equal(t, techcardarchive.ReasonArchiveRowInvalid, hole.Reason)
	}
}
