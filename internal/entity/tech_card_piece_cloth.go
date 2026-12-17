package entity

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// PIECE CLOTH (tech_card_piece_cloth, 0499) is the drape override of one cut piece. It lives outside
// TechCardInsert, every section digest and lock_version, like piece folds.

const (
	TechCardPieceClothMaxRowsPerCall = 200
	TechCardPieceClothMinLayer       = 0
	TechCardPieceClothMaxLayer       = 99
)

// TechCardPieceInterlining is a calibrated solver preset. The server owns the key dictionary only; the
// numbers (the piece's bend weight along the warp / the weft) live with the solver. "none" is an
// explicit no-interlining, empty is «not chosen».
type TechCardPieceInterlining string

const (
	TechCardPieceInterliningNone   TechCardPieceInterlining = "none"
	TechCardPieceInterliningSoft   TechCardPieceInterlining = "soft"
	TechCardPieceInterliningMedium TechCardPieceInterlining = "medium"
	TechCardPieceInterliningFirm   TechCardPieceInterlining = "firm"
)

var techCardPieceInterlinings = map[TechCardPieceInterlining]bool{
	TechCardPieceInterliningNone: true, TechCardPieceInterliningSoft: true,
	TechCardPieceInterliningMedium: true, TechCardPieceInterliningFirm: true,
}

// TechCardPieceClothInput is one keyed upsert. Layer NULL means derived by the client; Interlining
// empty means none. Both empty delete the stored row.
type TechCardPieceClothInput struct {
	PieceLineKey string
	Layer        sql.NullInt32
	Interlining  TechCardPieceInterlining
}

func (in TechCardPieceClothInput) Empty() bool { return !in.Layer.Valid && in.Interlining == "" }

// TechCardPieceCloth is one stored override. Only latest-write provenance is exposed on the wire.
type TechCardPieceCloth struct {
	TechCardPieceClothInput
	TechCardId int
	UpdatedBy  string
	UpdatedAt  time.Time
}

type TechCardPieceClothWrite struct {
	TechCardId int
	Pieces     []TechCardPieceClothInput
	By         string
}

// ValidateTechCardPieceClothWrite checks bounds, the preset dictionary and duplicate piece keys.
// Piece membership is checked by the store under the card row lock.
func ValidateTechCardPieceClothWrite(in *TechCardPieceClothWrite) error {
	if in.TechCardId <= 0 {
		return NewFieldViolation("tech_card_id", "required", "", "")
	}
	if len(in.Pieces) == 0 {
		return NewFieldViolation("pieces", "empty", "", "send at least one piece")
	}
	if len(in.Pieces) > TechCardPieceClothMaxRowsPerCall {
		return NewFieldViolation("pieces", "too_many", "",
			fmt.Sprintf("at most %d pieces per call", TechCardPieceClothMaxRowsPerCall))
	}
	seen := make(map[string]int, len(in.Pieces))
	for i := range in.Pieces {
		p := &in.Pieces[i]
		at := fmt.Sprintf("pieces[%d]", i)
		p.PieceLineKey = strings.TrimSpace(p.PieceLineKey)
		if p.PieceLineKey == "" {
			return NewFieldViolation(at+".piece_line_key", "required", "", "the piece's line_key")
		}
		if len(p.PieceLineKey) > TechCardSeamPieceKeyMaxBytes {
			return NewFieldViolation(at+".piece_line_key", "too_long", "", "the piece's line_key")
		}
		key := strings.ToUpper(p.PieceLineKey)
		if j, duplicate := seen[key]; duplicate {
			return NewFieldViolation(at+".piece_line_key", "duplicate", fmt.Sprintf("pieces[%d]", j),
				"one row per piece_line_key per call")
		}
		seen[key] = i
		if p.Layer.Valid && (p.Layer.Int32 < TechCardPieceClothMinLayer || p.Layer.Int32 > TechCardPieceClothMaxLayer) {
			return NewFieldViolation(at+".layer", "out_of_range", fmt.Sprint(p.Layer.Int32),
				fmt.Sprintf("%d..%d", TechCardPieceClothMinLayer, TechCardPieceClothMaxLayer))
		}
		p.Interlining = TechCardPieceInterlining(strings.TrimSpace(string(p.Interlining)))
		if p.Interlining != "" && !techCardPieceInterlinings[p.Interlining] {
			return NewFieldViolation(at+".interlining", "invalid", string(p.Interlining),
				"none, soft, medium, firm or empty")
		}
	}
	return nil
}
