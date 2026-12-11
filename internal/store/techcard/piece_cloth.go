package techcard

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// PIECE CLOTH (tech_card_piece_cloth, 0499) is keyed by a piece's stable line_key. Writes take the
// card row first, refuse released cards and never touch lock_version.

type pieceClothRow struct {
	TechCardId   int           `db:"tech_card_id"`
	PieceLineKey string        `db:"piece_line_key"`
	Layer        sql.NullInt32 `db:"layer"`
	Interlining  string        `db:"interlining"`
	UpdatedBy    string        `db:"updated_by"`
	UpdatedAt    time.Time     `db:"updated_at"`
}

func (s *Store) GetTechCardPieceCloth(ctx context.Context, techCardID int) ([]entity.TechCardPieceCloth, error) {
	return listTechCardPieceCloth(ctx, s.DB, techCardID)
}

func listTechCardPieceCloth(ctx context.Context, db dependency.DB, techCardID int) ([]entity.TechCardPieceCloth, error) {
	rows, err := storeutil.QueryListNamed[pieceClothRow](ctx, db, `
		SELECT tech_card_id, piece_line_key, layer, interlining, updated_by, updated_at
		FROM tech_card_piece_cloth
		WHERE tech_card_id = :id
		ORDER BY piece_line_key, id`, map[string]any{"id": techCardID})
	if err != nil {
		return nil, fmt.Errorf("load piece cloth of tech card %d: %w", techCardID, err)
	}
	out := make([]entity.TechCardPieceCloth, 0, len(rows))
	for _, r := range rows {
		out = append(out, entity.TechCardPieceCloth{
			TechCardPieceClothInput: entity.TechCardPieceClothInput{
				PieceLineKey: r.PieceLineKey, Layer: r.Layer,
				Interlining: entity.TechCardPieceInterlining(r.Interlining),
			},
			TechCardId: r.TechCardId, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

// SetTechCardPieceCloth keyed-upserts entries and deletes an entry whose values are both absent.
func (s *Store) SetTechCardPieceCloth(ctx context.Context, in entity.TechCardPieceClothWrite) ([]entity.TechCardPieceCloth, error) {
	if err := entity.ValidateTechCardPieceClothWrite(&in); err != nil {
		return nil, err
	}
	var out []entity.TechCardPieceCloth
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		// First action: serialize with the full card save before reading piece membership.
		if err := lockTechCardRow(ctx, db, in.TechCardId); err != nil {
			return err
		}
		if err := storeutil.RequireMutableTechCard(ctx, db, in.TechCardId); err != nil {
			return err
		}
		if err := writeTechCardPieceClothTx(ctx, db, in.TechCardId, in.Pieces, in.By); err != nil {
			return err
		}
		list, err := listTechCardPieceCloth(ctx, db, in.TechCardId)
		if err != nil {
			return err
		}
		out = list
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// writeTechCardPieceClothTx applies already shape-validated rows. The caller owns the transaction;
// membership is always re-checked against the pieces that actually landed in that transaction.
func writeTechCardPieceClothTx(ctx context.Context, db dependency.DB, techCardID int, pieces []entity.TechCardPieceClothInput, by string) error {
	keys, err := storeutil.QueryScalarListNamed[string](ctx, db, `
		SELECT line_key FROM tech_card_piece
		WHERE tech_card_id = :id AND line_key IS NOT NULL`, map[string]any{"id": techCardID})
	if err != nil {
		return fmt.Errorf("load piece keys of tech card %d: %w", techCardID, err)
	}
	mine := make(map[string]bool, len(keys))
	for _, key := range keys {
		mine[strings.ToUpper(strings.TrimSpace(key))] = true
	}
	for i, p := range pieces {
		if !mine[strings.ToUpper(strings.TrimSpace(p.PieceLineKey))] {
			return entity.NewFieldViolation(fmt.Sprintf("pieces[%d].piece_line_key", i),
				"piece_not_on_card", p.PieceLineKey, "the piece must belong to this card")
		}
		if p.Empty() {
			if err := storeutil.ExecNamed(ctx, db, `
				DELETE FROM tech_card_piece_cloth
				WHERE tech_card_id = :card AND piece_line_key = :piece`,
				map[string]any{"card": techCardID, "piece": p.PieceLineKey}); err != nil {
				return fmt.Errorf("clear piece cloth %s of tech card %d: %w", p.PieceLineKey, techCardID, err)
			}
			continue
		}
		if err := storeutil.ExecNamed(ctx, db, `
			INSERT INTO tech_card_piece_cloth
				(tech_card_id, piece_line_key, layer, interlining, created_by, updated_by)
			VALUES (:card, :piece, :layer, :interlining, :by, :by)
			ON DUPLICATE KEY UPDATE
				layer = VALUES(layer), interlining = VALUES(interlining),
				updated_by = VALUES(updated_by), updated_at = CURRENT_TIMESTAMP`,
			map[string]any{"card": techCardID, "piece": p.PieceLineKey, "layer": p.Layer,
				"interlining": string(p.Interlining), "by": by}); err != nil {
			return fmt.Errorf("set piece cloth %s of tech card %d: %w", p.PieceLineKey, techCardID, err)
		}
	}
	return nil
}

// restoreTechCardPieceClothTx full-replaces only when a new snapshot explicitly carried the list.
// nil means a snapshot older than this field and leaves today's rows alone; an empty list clears it.
func restoreTechCardPieceClothTx(ctx context.Context, db dependency.DB, techCardID int, tc *entity.TechCardInsert) error {
	if tc.RestorePieceCloth == nil {
		return nil
	}
	pieces := *tc.RestorePieceCloth
	if len(pieces) > 0 {
		in := entity.TechCardPieceClothWrite{TechCardId: techCardID, Pieces: pieces, By: tc.UpdatedBy}
		if err := entity.ValidateTechCardPieceClothWrite(&in); err != nil {
			return err
		}
		pieces = in.Pieces
	}
	if err := storeutil.ExecNamed(ctx, db, `DELETE FROM tech_card_piece_cloth WHERE tech_card_id = :id`,
		map[string]any{"id": techCardID}); err != nil {
		return fmt.Errorf("clear restored piece cloth of tech card %d: %w", techCardID, err)
	}
	return writeTechCardPieceClothTx(ctx, db, techCardID, pieces, tc.UpdatedBy)
}

func insertImportedPieceCloth(ctx context.Context, db dependency.DB, techCardID int, pieces []entity.TechCardPieceClothInput, by string) error {
	if len(pieces) == 0 {
		return nil
	}
	in := entity.TechCardPieceClothWrite{TechCardId: techCardID, Pieces: pieces, By: by}
	if err := entity.ValidateTechCardPieceClothWrite(&in); err != nil {
		return fmt.Errorf("imported piece cloth of tech card %d: %w", techCardID, err)
	}
	return writeTechCardPieceClothTx(ctx, db, techCardID, in.Pieces, by)
}
