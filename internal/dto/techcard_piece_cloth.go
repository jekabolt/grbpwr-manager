package dto

import (
	"database/sql"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TechCardPieceClothWriteFromPb converts the dedicated keyed-set payload. Output provenance is
// ignored; an absent layer remains SQL NULL.
func TechCardPieceClothWriteFromPb(techCardID int, pieces []*pb_common.TechCardPieceCloth, by string) (entity.TechCardPieceClothWrite, error) {
	return techCardPieceClothWriteFromPb(techCardID, pieces, by, false)
}

// TechCardPieceClothRestoreFromPb also accepts an explicit empty list, which means a new snapshot
// recorded that the card had no piece-cloth overrides.
func TechCardPieceClothRestoreFromPb(techCardID int, pieces []*pb_common.TechCardPieceCloth, by string) ([]entity.TechCardPieceClothInput, error) {
	in, err := techCardPieceClothWriteFromPb(techCardID, pieces, by, true)
	return in.Pieces, err
}

func techCardPieceClothWriteFromPb(techCardID int, pieces []*pb_common.TechCardPieceCloth, by string, allowEmpty bool) (entity.TechCardPieceClothWrite, error) {
	if len(pieces) > entity.TechCardPieceClothMaxRowsPerCall {
		return entity.TechCardPieceClothWrite{}, entity.NewFieldViolation("pieces", "too_many", "",
			fmt.Sprintf("at most %d pieces per call", entity.TechCardPieceClothMaxRowsPerCall))
	}
	in := entity.TechCardPieceClothWrite{TechCardId: techCardID, By: by,
		Pieces: make([]entity.TechCardPieceClothInput, 0, len(pieces))}
	for i, p := range pieces {
		at := fmt.Sprintf("pieces[%d]", i)
		if p == nil {
			return in, entity.NewFieldViolation(at, "required", "", "")
		}
		layer := sql.NullInt32{}
		if p.Layer != nil {
			layer = sql.NullInt32{Int32: p.GetLayer(), Valid: true}
		}
		in.Pieces = append(in.Pieces, entity.TechCardPieceClothInput{
			PieceLineKey: p.GetPieceLineKey(), Layer: layer,
			Interlining: entity.TechCardPieceInterlining(p.GetInterlining()),
		})
	}
	if !allowEmpty || len(in.Pieces) > 0 {
		if err := entity.ValidateTechCardPieceClothWrite(&in); err != nil {
			return in, err
		}
	} else if techCardID <= 0 {
		return in, entity.NewFieldViolation("tech_card_id", "required", "", "")
	}
	return in, nil
}

func TechCardPieceClothToPb(pieces []entity.TechCardPieceCloth) []*pb_common.TechCardPieceCloth {
	if len(pieces) == 0 {
		return nil
	}
	out := make([]*pb_common.TechCardPieceCloth, 0, len(pieces))
	for _, p := range pieces {
		row := &pb_common.TechCardPieceCloth{
			PieceLineKey: p.PieceLineKey, Interlining: string(p.Interlining), UpdatedBy: p.UpdatedBy,
			UpdatedAt: timestamppb.New(p.UpdatedAt),
		}
		if p.Layer.Valid {
			row.Layer = proto.Int32(p.Layer.Int32)
		}
		out = append(out, row)
	}
	return out
}
