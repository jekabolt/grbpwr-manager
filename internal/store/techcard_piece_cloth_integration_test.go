package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestTechCardPieceClothRoundTrip drives the keyed write, NULL presence, clear command, membership,
// released-card gate and no-lock_version rule through MySQL.
func TestTechCardPieceClothRoundTrip(t *testing.T) {
	if os.Getenv("CI") == "" &&
		!strings.Contains(testCfg.DSN, "127.0.0.1") &&
		!strings.Contains(testCfg.DSN, "localhost") {
		t.Skip("skipping outside CI unless the DSN targets a local container (avoids the configured prod DB)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	rig := newRTRig(t, ctx)
	fx := rtBuildMaximalCard(t, rig)
	T := rig.store.TechCards()

	before, err := T.GetTechCardById(ctx, fx.cardID)
	require.NoError(t, err)
	require.Empty(t, before.PieceCloth)

	list, err := T.SetTechCardPieceCloth(ctx, entity.TechCardPieceClothWrite{TechCardId: fx.cardID, By: "ann",
		Pieces: []entity.TechCardPieceClothInput{
			{PieceLineKey: rtPieceFront, Layer: sql.NullInt32{Int32: 0, Valid: true}, Interlining: entity.TechCardPieceInterliningSoft},
			{PieceLineKey: rtPieceBack, Interlining: entity.TechCardPieceInterliningMedium},
		}})
	require.NoError(t, err)
	require.Len(t, list, 2)
	byPiece := map[string]entity.TechCardPieceCloth{}
	for _, row := range list {
		byPiece[row.PieceLineKey] = row
	}
	require.Equal(t, sql.NullInt32{Int32: 0, Valid: true}, byPiece[rtPieceFront].Layer)
	require.Equal(t, entity.TechCardPieceInterliningSoft, byPiece[rtPieceFront].Interlining)
	require.False(t, byPiece[rtPieceBack].Layer.Valid)
	require.Equal(t, "ann", byPiece[rtPieceBack].UpdatedBy)

	after, err := T.GetTechCardById(ctx, fx.cardID)
	require.NoError(t, err)
	require.Equal(t, before.LockVersion, after.LockVersion, "piece cloth never bumps lock_version")
	require.Len(t, after.PieceCloth, 2)
	pbRows := dto.ConvertEntityTechCardToPb(after, dto.CostingFx{}).GetPieceCloth()
	require.Len(t, pbRows, 2)
	for _, row := range pbRows {
		if row.GetPieceLineKey() == rtPieceFront {
			require.NotNil(t, row.Layer, "explicit layer zero keeps wire presence")
		}
		if row.GetPieceLineKey() == rtPieceBack {
			require.Nil(t, row.Layer, "NULL layer stays absent on the wire")
		}
	}

	// Whole-entry replacement clears the layer, then an empty entry deletes the other row.
	list, err = T.SetTechCardPieceCloth(ctx, entity.TechCardPieceClothWrite{TechCardId: fx.cardID, By: "bob",
		Pieces: []entity.TechCardPieceClothInput{
			{PieceLineKey: rtPieceFront, Interlining: entity.TechCardPieceInterliningNone},
			{PieceLineKey: rtPieceBack},
		}})
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.False(t, list[0].Layer.Valid)
	require.Equal(t, entity.TechCardPieceInterliningNone, list[0].Interlining)
	require.Equal(t, "bob", list[0].UpdatedBy)

	_, err = T.SetTechCardPieceCloth(ctx, entity.TechCardPieceClothWrite{TechCardId: fx.cardID, By: "ann",
		Pieces: []entity.TechCardPieceClothInput{{PieceLineKey: "01FOREIGNPIECE000000000001", Layer: sql.NullInt32{Int32: 1, Valid: true}}}})
	var ve *entity.ValidationError
	require.ErrorAs(t, err, &ve)
	require.Equal(t, "pieces[0].piece_line_key", ve.Field)
	require.Equal(t, "piece_not_on_card", ve.Reason)

	_, err = testDB.ExecContext(ctx, "UPDATE tech_card SET approval_state = 'released' WHERE id = ?", fx.cardID)
	require.NoError(t, err)
	_, err = T.SetTechCardPieceCloth(ctx, entity.TechCardPieceClothWrite{TechCardId: fx.cardID, By: "ann",
		Pieces: []entity.TechCardPieceClothInput{{PieceLineKey: rtPieceFront}}})
	require.ErrorIs(t, err, entity.ErrTechCardReleased)
	list, err = T.GetTechCardPieceCloth(ctx, fx.cardID)
	require.NoError(t, err)
	require.Len(t, list, 1, "released-card refusal writes nothing")
}
