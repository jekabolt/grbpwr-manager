package entity

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func clothTestWrite() TechCardPieceClothWrite {
	return TechCardPieceClothWrite{TechCardId: 7, By: "ann", Pieces: []TechCardPieceClothInput{{
		PieceLineKey: " PIECE-FRONT ", Layer: sql.NullInt32{Int32: 0, Valid: true},
		Interlining: TechCardPieceInterliningSoft,
	}}}
}

func TestValidateTechCardPieceClothWriteAcceptsBoundsNullAndDictionary(t *testing.T) {
	in := clothTestWrite()
	require.NoError(t, ValidateTechCardPieceClothWrite(&in))
	require.Equal(t, "PIECE-FRONT", in.Pieces[0].PieceLineKey)
	require.True(t, in.Pieces[0].Layer.Valid, "explicit layer zero keeps presence")
	require.Zero(t, in.Pieces[0].Layer.Int32)

	for _, key := range []TechCardPieceInterlining{
		TechCardPieceInterliningNone, TechCardPieceInterliningMedium,
		TechCardPieceInterliningFirm, TechCardPieceInterliningSoft,
	} {
		in := clothTestWrite()
		in.Pieces[0].Interlining = key
		require.NoError(t, ValidateTechCardPieceClothWrite(&in), key)
	}

	clear := clothTestWrite()
	clear.Pieces[0].Layer = sql.NullInt32{}
	clear.Pieces[0].Interlining = ""
	require.NoError(t, ValidateTechCardPieceClothWrite(&clear))
	require.True(t, clear.Pieces[0].Empty(), "NULL layer plus empty key is the delete command")
}

func TestValidateTechCardPieceClothWriteRefusals(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*TechCardPieceClothWrite)
		field string
	}{
		{"no card", func(w *TechCardPieceClothWrite) { w.TechCardId = 0 }, "tech_card_id"},
		{"empty", func(w *TechCardPieceClothWrite) { w.Pieces = nil }, "pieces"},
		{"no piece", func(w *TechCardPieceClothWrite) { w.Pieces[0].PieceLineKey = " " }, "pieces[0].piece_line_key"},
		{"long piece", func(w *TechCardPieceClothWrite) { w.Pieces[0].PieceLineKey = strings.Repeat("p", 27) }, "pieces[0].piece_line_key"},
		{"layer below", func(w *TechCardPieceClothWrite) { w.Pieces[0].Layer = sql.NullInt32{Int32: -1, Valid: true} }, "pieces[0].layer"},
		{"layer above", func(w *TechCardPieceClothWrite) { w.Pieces[0].Layer = sql.NullInt32{Int32: 100, Valid: true} }, "pieces[0].layer"},
		{"interlining", func(w *TechCardPieceClothWrite) { w.Pieces[0].Interlining = "heavy" }, "pieces[0].interlining"},
		{"duplicate", func(w *TechCardPieceClothWrite) {
			p := w.Pieces[0]
			p.PieceLineKey = "piece-front"
			w.Pieces = append(w.Pieces, p)
		}, "pieces[1].piece_line_key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := clothTestWrite()
			tc.edit(&in)
			err := ValidateTechCardPieceClothWrite(&in)
			require.Error(t, err)
			var ve *ValidationError
			require.ErrorAs(t, err, &ve)
			require.Equal(t, tc.field, ve.Field)
		})
	}
}
