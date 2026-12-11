package techcard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/fusingops"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// CLOTH FORM (tech_card_cloth_form, 0497) — the store half. See entity/tech_card_cloth_form.go.
//
// The store computes every server part of the input digest from its own tables, in the same
// transaction that reads or writes the rows. A save is ACCEPTED AS STALE when the inputs moved under
// the client while it computed (a first drape takes minutes; a colleague's small edit must not throw
// that away — a stale shape is the best start for a re-fit), and REFUSED only when the structure
// moved (the shape is not a shape of this garment any more). Rows are never deleted for being stale
// or unusable — an undone edit makes them current again; only the per-slot cap prunes, and it never
// prunes the row matching today's input.
//
// The shape is a cache derived from the card, not card content: no lock_version bump, no release
// freeze, no section digest, no archive snapshot.

// clothFormMetaRow is a stored shape without its bytes (InnoDB keeps long BLOBs off-page, so this
// read never touches them).
type clothFormMetaRow struct {
	Id              int64     `db:"id"`
	FormatVersion   int       `db:"format_version"`
	InputDigest     string    `db:"input_digest"`
	StructureDigest string    `db:"structure_digest"`
	PatternDigest   string    `db:"pattern_digest"`
	SeamsDigest     string    `db:"seams_digest"`
	FoldsDigest     string    `db:"folds_digest"`
	FabricDigest    string    `db:"fabric_digest"`
	MannequinDigest string    `db:"mannequin_digest"`
	BuildDigest     string    `db:"build_digest"`
	Build           []byte    `db:"build"`
	VertexCount     int       `db:"vertex_count"`
	TriangleCount   int       `db:"triangle_count"`
	Panels          []byte    `db:"panels"`
	PayloadBytes    int       `db:"payload_bytes"`
	SettleReason    string    `db:"settle_reason"`
	SettleThreshold float64   `db:"settle_threshold_mm"`
	SettleWindow    int       `db:"settle_window_steps"`
	SettleSteps     int       `db:"settle_steps"`
	SettleResidual  float64   `db:"settle_residual_mm"`
	SavedBy         string    `db:"saved_by"`
	SavedAt         time.Time `db:"saved_at"`
}

func (r clothFormMetaRow) settle() entity.ClothFormSettle {
	return entity.ClothFormSettle{
		Reason: entity.ClothFormSettleReason(r.SettleReason), ThresholdMm: r.SettleThreshold,
		WindowSteps: r.SettleWindow, Steps: r.SettleSteps, ResidualMm: r.SettleResidual,
	}
}

func (r clothFormMetaRow) digest() entity.ClothFormDigest {
	return entity.ClothFormDigest{
		Structure: r.StructureDigest, Pattern: r.PatternDigest, Seams: r.SeamsDigest,
		Folds: r.FoldsDigest, Fabric: r.FabricDigest, Mannequin: r.MannequinDigest,
	}
}

func clothFormSlotArgs(slot entity.ClothFormSlot) map[string]any {
	return map[string]any{"card": slot.TechCardId, "size": slot.SizeId, "model": slot.ModelId}
}

// GetTechCardWithClothFormInput is GetTechCardByIdConsistent plus the save token of one slot and the
// hashed inputs the card does not carry (entity.ClothFormSources.CardInput), read in the same
// REPEATABLE READ snapshot as the card: the token names exactly the data the client computes a shape
// on — the card and the model alike — so an edit made after this read, or an edit and its undo, can
// never pass for fresh. The card comes back as the read answers it, already repaired
// (fusingops.DropDanglingFusingRefs): the token is computed on that answer, not on the rows behind it.
func (s *Store) GetTechCardWithClothFormInput(ctx context.Context, id int, slot entity.ClothFormSlot) (*entity.TechCard, entity.ClothFormCardInput, error) {
	slot.TechCardId = id
	if err := entity.ValidateClothFormSlot(slot); err != nil {
		return nil, entity.ClothFormCardInput{}, err
	}
	var (
		card *entity.TechCard
		in   entity.ClothFormCardInput
	)
	err := s.readTxFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		c, err := rep.TechCards().GetTechCardById(ctx, id)
		if err != nil {
			return err
		}
		if err := requireClothFormSlot(ctx, rep.DB(), slot); err != nil {
			return err
		}
		src, err := loadClothFormSources(ctx, rep, slot, c)
		if err != nil {
			return err
		}
		// Assigned, never appended: the tx func may retry.
		card, in = c, src.CardInput(slot)
		return nil
	})
	if err != nil {
		return nil, entity.ClothFormCardInput{}, fmt.Errorf("failed to get tech card with cloth form input: %w", err)
	}
	return card, in, nil
}

// GetTechCardClothForm returns the best shape of a slot: the one computed on today's inputs and this
// build (fresh), else the newest one with today's structure and format (stale, with the moved parts),
// else none. The tokens of the answer are cf1 state ids, for comparison; the save token comes from
// GetTechCardWithClothFormInput, with the card data.
func (s *Store) GetTechCardClothForm(ctx context.Context, in entity.ClothFormRead) (entity.ClothFormResult, error) {
	if err := entity.ValidateClothFormRead(&in); err != nil {
		return entity.ClothFormResult{}, err
	}
	var out entity.ClothFormResult
	// One snapshot for the sources and the rows: a save committing between the two reads must not
	// pair today's digest with yesterday's rows.
	err := s.readTxFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		if err := requireClothFormSlot(ctx, db, in.Slot); err != nil {
			return err
		}
		src, err := loadClothFormSources(ctx, rep, in.Slot, nil)
		if err != nil {
			return err
		}
		cur := src.Digest()
		buildDigest := in.Build.Digest()
		rows, err := listClothFormMeta(ctx, db, in.Slot)
		if err != nil {
			return err
		}
		res := entity.ClothFormResult{State: entity.ClothFormStateNone, CurrentToken: cur.StateId(in.Slot)}
		pick := -1
		for i, r := range rows {
			state, moved, ok := entity.JudgeClothForm(r.digest(), r.BuildDigest, r.FormatVersion, cur, buildDigest)
			if !ok {
				continue
			}
			if state == entity.ClothFormStateFresh {
				pick, res.State, res.StaleReasons = i, state, nil
				break
			}
			// rows are newest first: the first usable stale row is the newest one; keep looking only
			// for a fresh row further down.
			if pick < 0 {
				pick, res.State, res.StaleReasons = i, state, moved
			}
		}
		if pick >= 0 {
			rec, err := loadClothFormRecord(ctx, db, in.Slot, rows[pick])
			if err != nil {
				return err
			}
			res.Form = &rec
			res.FormToken = rows[pick].digest().StateId(in.Slot)
		}
		out = res // assigned, never appended: the tx func may retry
		return nil
	})
	if err != nil {
		return entity.ClothFormResult{}, err
	}
	return out, nil
}

// SaveTechCardClothForm stores a shape under the input it was computed on (the token's parts + the
// build) and prunes the slot. The answer carries no bytes: the client has them.
func (s *Store) SaveTechCardClothForm(ctx context.Context, in entity.ClothFormSave) (entity.ClothFormResult, error) {
	computedOn, err := entity.ValidateClothFormSave(&in)
	if err != nil {
		return entity.ClothFormResult{}, err
	}
	buildJSON, err := json.Marshal(in.Build)
	if err != nil {
		return entity.ClothFormResult{}, fmt.Errorf("encode cloth form build: %w", err)
	}
	panelsJSON, err := json.Marshal(in.Form.Panels)
	if err != nil {
		return entity.ClothFormResult{}, fmt.Errorf("encode cloth form panels: %w", err)
	}
	buildDigest := in.Build.Digest()
	inputDigest := entity.ClothFormInputDigest(computedOn, buildDigest, in.Form.FormatVersion)
	var out entity.ClothFormResult
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		// The card row first, as every tech-card child write does: the card save that deletes a piece
		// holds the same row, so the sources below are read after it, never half-way through it.
		// Taken FOR UPDATE and left unchanged — no lock_version bump.
		if err := lockTechCardRow(ctx, db, in.Slot.TechCardId); err != nil {
			return err
		}
		if err := requireClothFormSlot(ctx, db, in.Slot); err != nil {
			return err
		}
		src, err := loadClothFormSources(ctx, rep, in.Slot, nil)
		if err != nil {
			return err
		}
		cur := src.Digest()
		if computedOn.Structure != cur.Structure {
			return entity.ErrClothFormStructureMoved
		}
		var modelID any
		if in.Slot.ModelId > 0 {
			modelID = in.Slot.ModelId
		}
		args := clothFormSlotArgs(in.Slot)
		maps.Copy(args, map[string]any{
			"model_id": modelID, "format": in.Form.FormatVersion, "input": inputDigest,
			"structure": computedOn.Structure, "pattern": computedOn.Pattern, "seams": computedOn.Seams,
			"folds": computedOn.Folds, "fabric": computedOn.Fabric, "mannequin": computedOn.Mannequin,
			"build_digest": buildDigest, "build": string(buildJSON),
			"vertices": in.Form.VertexCount, "triangles_n": in.Form.TriangleCount, "panels": string(panelsJSON),
			"positions": in.Form.Positions, "flat": in.Form.Flat, "triangles": in.Form.Triangles,
			"bytes": in.Form.Bytes(), "by": in.By,
		})
		st := in.Form.Settle
		maps.Copy(args, map[string]any{
			"settle_reason": string(st.Reason), "settle_threshold": st.ThresholdMm,
			"settle_window": st.WindowSteps, "settle_steps": st.Steps, "settle_residual": st.ResidualMm,
		})
		// Same input twice (two tabs, a retry, a longer settle): both are shapes of one input; the newer
		// one replaces the stored one unless that one rested and the new one did not
		// (entity.ClothFormSettleReplaces). No race: two saves of one card queue on the card row locked
		// above, so the second one reads the first one's row here.
		prev, err := storeutil.QueryListNamed[clothFormMetaRow](ctx, db, `
			SELECT id, settle_reason, settle_threshold_mm, settle_window_steps, settle_steps, settle_residual_mm
			FROM tech_card_cloth_form
			WHERE tech_card_id = :card AND size_id = :size AND model_key = :model AND input_digest = :input
			FOR UPDATE`, args)
		if err != nil {
			return fmt.Errorf("read cloth form of tech card %d: %w", in.Slot.TechCardId, err)
		}
		kept := false
		switch {
		case len(prev) == 0:
			if err := storeutil.ExecNamed(ctx, db, `
				INSERT INTO tech_card_cloth_form (
					tech_card_id, size_id, model_id, model_key, format_version, input_digest,
					structure_digest, pattern_digest, seams_digest, folds_digest, fabric_digest,
					mannequin_digest, build_digest, build, vertex_count, triangle_count, panels,
					positions, flat, triangles, payload_bytes, settle_reason, settle_threshold_mm,
					settle_window_steps, settle_steps, settle_residual_mm, saved_by, saved_at)
				VALUES (
					:card, :size, :model_id, :model, :format, :input,
					:structure, :pattern, :seams, :folds, :fabric,
					:mannequin, :build_digest, :build, :vertices, :triangles_n, :panels,
					:positions, :flat, :triangles, :bytes, :settle_reason, :settle_threshold,
					:settle_window, :settle_steps, :settle_residual, :by, CURRENT_TIMESTAMP(6))`, args); err != nil {
				return fmt.Errorf("write cloth form of tech card %d: %w", in.Slot.TechCardId, err)
			}
		case entity.ClothFormSettleReplaces(st, prev[0].settle()):
			args["id"] = prev[0].Id
			if err := storeutil.ExecNamed(ctx, db, `
				UPDATE tech_card_cloth_form SET
					build = :build, vertex_count = :vertices, triangle_count = :triangles_n, panels = :panels,
					positions = :positions, flat = :flat, triangles = :triangles, payload_bytes = :bytes,
					settle_reason = :settle_reason, settle_threshold_mm = :settle_threshold,
					settle_window_steps = :settle_window, settle_steps = :settle_steps,
					settle_residual_mm = :settle_residual, saved_by = :by, saved_at = CURRENT_TIMESTAMP(6)
				WHERE id = :id`, args); err != nil {
				return fmt.Errorf("replace cloth form of tech card %d: %w", in.Slot.TechCardId, err)
			}
		default:
			kept = true // the stored shape of this input rested and the new one did not: it stays, untouched
		}
		if err := pruneClothForms(ctx, db, in.Slot, entity.ClothFormInputDigest(cur, buildDigest, entity.ClothFormFormatV1)); err != nil {
			return err
		}
		rows, err := listClothFormMeta(ctx, db, in.Slot)
		if err != nil {
			return err
		}
		res := entity.ClothFormResult{CurrentToken: cur.StateId(in.Slot), FormToken: computedOn.StateId(in.Slot), KeptExisting: kept}
		res.State, res.StaleReasons, _ = entity.JudgeClothForm(computedOn, buildDigest, in.Form.FormatVersion, cur, buildDigest)
		for _, r := range rows {
			if r.InputDigest == inputDigest {
				rec, err := clothFormMetaRecord(in.Slot, r)
				if err != nil {
					return err
				}
				res.Form = &rec
				break
			}
		}
		out = res // assigned, never appended: the tx func may retry
		return nil
	})
	if err != nil {
		return entity.ClothFormResult{}, err
	}
	return out, nil
}

// requireClothFormSlot: the card must exist (NotFound), the size must exist and be in the card's size
// range, the fit model must exist (field-addressed, so the screen can say which). The range is checked
// here and not by a foreign key: a card save deletes and re-inserts tech_card_size, and a cascade
// from it would wipe every shape on every save. A size taken out of the range leaves its shapes
// stored but unreachable; putting it back makes them readable again.
func requireClothFormSlot(ctx context.Context, db dependency.DB, slot entity.ClothFormSlot) error {
	// One row, four columns: the answer never depends on the order of rows of a UNION.
	n, err := storeutil.QueryNamedOne[struct {
		Card    int `db:"card_n"`
		Size    int `db:"size_n"`
		InRange int `db:"in_range_n"`
		Model   int `db:"model_n"`
	}](ctx, db, `
		SELECT (SELECT COUNT(*) FROM tech_card WHERE id = :card) AS card_n,
		       (SELECT COUNT(*) FROM size WHERE id = :size) AS size_n,
		       (SELECT COUNT(*) FROM tech_card_size WHERE tech_card_id = :card AND size_id = :size) AS in_range_n,
		       (SELECT COUNT(*) FROM model WHERE id = :model) AS model_n`, clothFormSlotArgs(slot))
	if err != nil {
		return fmt.Errorf("check cloth form slot of tech card %d: %w", slot.TechCardId, err)
	}
	if n.Card == 0 {
		return fmt.Errorf("tech card %d: %w", slot.TechCardId, sql.ErrNoRows)
	}
	if n.Size == 0 {
		return entity.NewFieldViolation("size_id", "size_not_found", "", "")
	}
	if n.InRange == 0 {
		return entity.NewFieldViolation("size_id", "size_not_in_range", "", "a size of the card's size range")
	}
	if slot.ModelId > 0 && n.Model == 0 {
		return entity.NewFieldViolation("model_id", "model_not_found", "", "0 is the default mannequin")
	}
	return nil
}

func listClothFormMeta(ctx context.Context, db dependency.DB, slot entity.ClothFormSlot) ([]clothFormMetaRow, error) {
	rows, err := storeutil.QueryListNamed[clothFormMetaRow](ctx, db, `
		SELECT id, format_version, input_digest, structure_digest, pattern_digest, seams_digest,
		       folds_digest, fabric_digest, mannequin_digest, build_digest, build, vertex_count,
		       triangle_count, panels, payload_bytes, settle_reason, settle_threshold_mm,
		       settle_window_steps, settle_steps, settle_residual_mm, saved_by, saved_at
		FROM tech_card_cloth_form
		WHERE tech_card_id = :card AND size_id = :size AND model_key = :model
		ORDER BY saved_at DESC, id DESC`, clothFormSlotArgs(slot))
	if err != nil {
		return nil, fmt.Errorf("list cloth forms of tech card %d: %w", slot.TechCardId, err)
	}
	return rows, nil
}

func clothFormMetaRecord(slot entity.ClothFormSlot, r clothFormMetaRow) (entity.ClothFormRecord, error) {
	rec := entity.ClothFormRecord{
		Slot: slot, Digest: r.digest(), BuildDigest: r.BuildDigest, PayloadBytes: r.PayloadBytes,
		SavedBy: r.SavedBy, SavedAt: r.SavedAt,
		Form: entity.ClothFormPayload{
			FormatVersion: r.FormatVersion, VertexCount: r.VertexCount, TriangleCount: r.TriangleCount,
			Settle: r.settle(),
		},
	}
	if err := json.Unmarshal(r.Build, &rec.Build); err != nil {
		return entity.ClothFormRecord{}, fmt.Errorf("decode cloth form %d build: %w", r.Id, err)
	}
	if err := json.Unmarshal(r.Panels, &rec.Form.Panels); err != nil {
		return entity.ClothFormRecord{}, fmt.Errorf("decode cloth form %d panels: %w", r.Id, err)
	}
	return rec, nil
}

func loadClothFormRecord(ctx context.Context, db dependency.DB, slot entity.ClothFormSlot, r clothFormMetaRow) (entity.ClothFormRecord, error) {
	rec, err := clothFormMetaRecord(slot, r)
	if err != nil {
		return entity.ClothFormRecord{}, err
	}
	blob, err := storeutil.QueryNamedOne[struct {
		Positions []byte `db:"positions"`
		Flat      []byte `db:"flat"`
		Triangles []byte `db:"triangles"`
	}](ctx, db, `SELECT positions, flat, triangles FROM tech_card_cloth_form WHERE id = :id`,
		map[string]any{"id": r.Id})
	if err != nil {
		return entity.ClothFormRecord{}, fmt.Errorf("load cloth form %d: %w", r.Id, err)
	}
	rec.Form.Positions, rec.Form.Flat, rec.Form.Triangles = blob.Positions, blob.Flat, blob.Triangles
	return rec, nil
}

// pruneClothForms keeps the newest entity.ClothFormKeepVersions rows of a slot, plus the row whose
// input is today's (a stale save from another tab must not push the fresh shape out).
func pruneClothForms(ctx context.Context, db dependency.DB, slot entity.ClothFormSlot, currentInput string) error {
	rows, err := listClothFormMeta(ctx, db, slot)
	if err != nil {
		return err
	}
	if len(rows) <= entity.ClothFormKeepVersions {
		return nil
	}
	keep := map[int64]bool{}
	for _, r := range rows {
		if r.InputDigest == currentInput {
			keep[r.Id] = true
		}
	}
	for _, r := range rows {
		if len(keep) >= entity.ClothFormKeepVersions {
			break
		}
		keep[r.Id] = true
	}
	var drop []int64
	for _, r := range rows {
		if !keep[r.Id] {
			drop = append(drop, r.Id)
		}
	}
	if len(drop) == 0 {
		return nil
	}
	if err := storeutil.ExecNamed(ctx, db, `DELETE FROM tech_card_cloth_form WHERE id IN (:ids)`,
		map[string]any{"ids": drop}); err != nil {
		return fmt.Errorf("prune cloth forms of tech card %d: %w", slot.TechCardId, err)
	}
	return nil
}

// loadClothFormSources reads every server input of a shape: pieces and strips, confirmed seams,
// cloth-scope sheets (with their bytes' sha256) and block links, folds, roll-goods lines, and the fit
// model. Nullable columns are read as text ("" for NULL), so NULL and a value never hash alike.
func loadClothFormSources(ctx context.Context, rep dependency.Repository, slot entity.ClothFormSlot, card *entity.TechCard) (entity.ClothFormSources, error) {
	var src entity.ClothFormSources
	db := rep.DB()
	// The card as the read answers it: GetTechCard passes the one it returns, the cloth-form read and
	// save load it the same way in their own snapshot, so all three name the same answer.
	if card == nil {
		c, err := rep.TechCards().GetTechCardById(ctx, slot.TechCardId)
		if err != nil {
			return src, fmt.Errorf("load cloth form card %d: %w", slot.TechCardId, err)
		}
		card = c
	}
	// Repaired as every card read repairs its answer (fusingops.DropDanglingFusingRefs, the first step
	// of readTechCardForResponseWith; a second repair changes nothing): a dangling interlining reference
	// takes a piece's fusing and the sheets and DXF block links of its line out of the answer while the
	// rows keep them. The pieces' fusing, the sheets and the block links are hashed from this answer,
	// so a card repaired on read and the same card once a save has written the repair hash alike.
	fusingops.DropDanglingFusingRefs(&card.TechCardInsert)
	args := clothFormSlotArgs(slot)
	// A BOM line is named by its line_key: a card save re-inserts the lines under new ids.
	pieces, err := storeutil.QueryListNamed[struct {
		LineKey          string `db:"line_key"`
		PiecesPerGarment int    `db:"pieces_per_garment"`
		Mirrored         bool   `db:"mirrored"`
		CutSymmetry      string `db:"cut_symmetry"`
		Ungraded         bool   `db:"ungraded"`
		Grainline        string `db:"grainline"`
		Fused            string `db:"fused"`
		FusingMode       string `db:"fusing_mode"`
		FusingEdges      string `db:"fusing_edges"`
		FusingZone       string `db:"fusing_zone"`
		FusingWidth      string `db:"fusing_width_mm"`
		FusingInset      string `db:"fusing_inset_mm"`
		FusingInsetNet   string `db:"fusing_inset_net"`
		FusingDarts      string `db:"fusing_darts"`
		FusingGrain      string `db:"fusing_grain"`
		FusingBaseSize   string `db:"fusing_base_size_id"`
		FusingLine       string `db:"fusing_line"`
		ClothLayer       string `db:"cloth_layer"`
		ClothInterlining string `db:"cloth_interlining"`
	}](ctx, db, `
		SELECT p.line_key, p.pieces_per_garment, p.mirrored, COALESCE(p.cut_symmetry, '') AS cut_symmetry,
		       p.ungraded, p.grainline, CAST(p.fused AS CHAR) AS fused,
		       IF(p.fused, COALESCE(p.fusing_mode, '`+string(entity.PieceFusingModeFull)+`'), '') AS fusing_mode,
		       IF(p.fused, COALESCE(CAST(p.fusing_edges AS CHAR), ''), '') AS fusing_edges,
		       IF(p.fused, COALESCE(CAST(p.fusing_zone AS CHAR), ''), '') AS fusing_zone,
		       COALESCE(CAST(IF(p.fused AND p.fusing_mode = '`+string(entity.PieceFusingModeStrip)+`',
		           COALESCE(p.fusing_width_mm, tc.required_seam_allowance_mm, ws.default_seam_allowance_mm),
		           NULL) AS CHAR), '') AS fusing_width_mm,
		       COALESCE(CAST(IF(p.fused AND NOT COALESCE(p.fusing_inset_net, FALSE),
		           COALESCE(p.fusing_inset_mm, `+clothFormFusingInsetDefaultMm+`), NULL) AS CHAR), '') AS fusing_inset_mm,
		       IF(p.fused, IF(COALESCE(p.fusing_inset_net, FALSE), '1', '0'), '') AS fusing_inset_net,
		       IF(p.fused, COALESCE(p.fusing_darts, '`+clothFormFusingDartsDefault+`'), '') AS fusing_darts,
		       IF(p.fused, IF(COALESCE(p.fusing_grain, '`+clothFormFusingGrainAsPiece+`') = '`+clothFormFusingGrainAsPiece+`',
		           p.grainline, p.fusing_grain), '') AS fusing_grain,
		       IF(p.fused, COALESCE(CAST(p.fusing_base_size_id AS CHAR), ''), '') AS fusing_base_size_id,
		       IF(p.fused, COALESCE(fb.line_key, ''), '') AS fusing_line,
		       COALESCE(CAST(pc.layer AS CHAR), '') AS cloth_layer,
		       COALESCE(pc.interlining, '') AS cloth_interlining
		FROM tech_card_piece p
		JOIN tech_card tc ON tc.id = p.tech_card_id
		LEFT JOIN workshop_settings ws ON ws.id = 1
		LEFT JOIN tech_card_bom_item fb ON fb.id = p.fusing_bom_item_id
		LEFT JOIN tech_card_piece_cloth pc
		  ON pc.tech_card_id = p.tech_card_id AND pc.piece_line_key = p.line_key
		WHERE p.tech_card_id = :card AND p.line_key IS NOT NULL`, args)
	if err != nil {
		return src, fmt.Errorf("load cloth form pieces of tech card %d: %w", slot.TechCardId, err)
	}
	// A fused piece with no interlining line chosen reads the card's sole interlining line (the rule of
	// TechCardPiece.FusingBomItemId), so the resolved line is hashed, not the NULL.
	soleInterlining, err := soleInterliningLineKey(ctx, db, slot.TechCardId)
	if err != nil {
		return src, err
	}
	for _, p := range pieces {
		if p.Fused == "1" && p.FusingLine == "" {
			p.FusingLine = soleInterlining
		}
		src.Pieces = append(src.Pieces, entity.ClothFormPieceSource{
			LineKey: p.LineKey, PiecesPerGarment: p.PiecesPerGarment, Mirrored: p.Mirrored,
			CutSymmetry: p.CutSymmetry, Ungraded: p.Ungraded, Grainline: p.Grainline,
			Cloth: []string{p.ClothLayer, p.ClothInterlining},
			Fusing: []string{p.Fused, p.FusingMode, p.FusingEdges, p.FusingZone, p.FusingWidth, p.FusingInset,
				p.FusingInsetNet, p.FusingDarts, p.FusingGrain, p.FusingBaseSize, p.FusingLine},
		})
	}
	answeredPieceFusing(src.Pieces, card)

	// Strips through the one length function (CutStripLengthMm, with the stale-seam mark the card read
	// sets): what is hashed is the panel the client drapes — its cut and sewn length on this size and
	// its width — so seam_mm, a seam going stale or a manual cut moves it, and an edit of a column the
	// length does not read (fit on a manual-cut strip) does not.
	strips, err := cutStripRows(ctx, db, []int{slot.TechCardId})
	if err != nil {
		return src, fmt.Errorf("load cloth form strips of tech card %d: %w", slot.TechCardId, err)
	}
	for i := range strips {
		st := &strips[i]
		cut, sewn := "", ""
		if mm, ok := entity.CutStripLengthMm(st, slot.SizeId); ok {
			cut, sewn = strconv.Itoa(mm), entity.CutStripSewnMm(st, mm).String()
		}
		seamKey := ""
		if st.SeamKey.Valid {
			seamKey = st.SeamKey.String
		}
		src.Strips = append(src.Strips, entity.ClothFormStripSource{
			LineKey: st.LineKey, Qty: st.Qty, SeamKey: seamKey,
			Length:     []string{cut, sewn, st.WidthMm.String()},
			FabricLine: st.BomLineKey,
		})
	}

	seamArgs := clothFormSlotArgs(slot)
	seamArgs["confirmed"] = string(entity.TechCardSeamConfirmed)
	seams, err := storeutil.QueryListNamed[struct {
		SeamKey   string `db:"seam_key"`
		Kind      string `db:"kind"`
		Direction string `db:"direction"`
		SideA     []byte `db:"side_a"`
		SideB     []byte `db:"side_b"`
	}](ctx, db, `
		SELECT seam_key, kind, direction, side_a, side_b
		FROM tech_card_seam
		WHERE tech_card_id = :card AND status = :confirmed AND (size_id IS NULL OR size_id = :size)`, seamArgs)
	if err != nil {
		return src, fmt.Errorf("load cloth form seams of tech card %d: %w", slot.TechCardId, err)
	}
	for _, sm := range seams {
		src.Seams = append(src.Seams, entity.ClothFormSeamSource{
			SeamKey: sm.SeamKey, Kind: entity.TechCardSeamKind(sm.Kind), Direction: sm.Direction,
			SideA: sm.SideA, SideB: sm.SideB,
		})
	}

	// One set of fabric lines for sheets, links and the fabric part — the rule loadSeamSources follows.
	lines, err := loadRollGoodsLines(ctx, db, slot.TechCardId)
	if err != nil {
		return src, err
	}
	// Sheets and block links as the answer holds them, bucketed by the rule the seams and areas use;
	// with them the bytes of every sheet (a re-upload may keep the url and the version; 0423 records
	// the sha256).
	sheets, blocks, shas := answeredSheets(card)
	src.Sheets = entity.WithoutInterliningScopes(sheetRefsByScope(sheets, lines), lines)
	src.Blocks = entity.WithoutInterliningScopes(blockRefsByScope(blocks, lines), lines)
	src.SheetSHA256 = shas

	folds, err := storeutil.QueryListNamed[struct {
		FoldKey      string `db:"fold_key"`
		PieceLineKey string `db:"piece_line_key"`
		Seq          string `db:"seq"`
		Kind         string `db:"kind"`
		LineUV       []byte `db:"line_uv"`
		FlipAt       []byte `db:"flip_at"`
		EdgeHint     string `db:"edge_hint"`
		EdgeSamples  []byte `db:"edge_samples"`
		OffsetMM     string `db:"offset_mm"`
		ContourSig   string `db:"contour_sig"`
		SizeKey      string `db:"size_key"`
		AngleDeg     string `db:"angle_deg"`
		Strength     string `db:"strength"`
	}](ctx, db, `
		SELECT fold_key, piece_line_key, CAST(seq AS CHAR) AS seq, kind, line_uv, flip_at, edge_hint,
		       edge_samples, CAST(offset_mm AS CHAR) AS offset_mm, contour_sig, CAST(size_key AS CHAR) AS size_key,
		       COALESCE(CAST(angle_deg AS CHAR), '') AS angle_deg,
		       COALESCE(CAST(strength AS CHAR), '') AS strength
		FROM tech_card_piece_fold
		WHERE tech_card_id = :card AND (size_id IS NULL OR size_id = :size)`, args)
	if err != nil {
		return src, fmt.Errorf("load cloth form folds of tech card %d: %w", slot.TechCardId, err)
	}
	for _, f := range folds {
		src.Folds = append(src.Folds, entity.ClothFormFoldSource{
			FoldKey: f.FoldKey + "/" + f.SizeKey,
			Body: []string{f.PieceLineKey, f.Seq, f.Kind, string(f.LineUV), string(f.FlipAt), f.EdgeHint,
				string(f.EdgeSamples), f.OffsetMM, f.ContourSig, f.AngleDeg, f.Strength},
		})
	}

	fabric, err := storeutil.QueryListNamed[struct {
		LineKey    string `db:"line_key"`
		Purpose    string `db:"purpose"`
		Section    string `db:"section"`
		MaterialId int64  `db:"material_id"`
		LineWeight string `db:"line_weight_gsm"`
		LineNap    string `db:"line_direction"`
		WeightGsm  string `db:"weight_gsm"`
		Direction  string `db:"fabric_direction"`
		Shrinkage  string `db:"shrinkage_pct"`
	}](ctx, db, `SELECT COALESCE(b.line_key, '') AS line_key, COALESCE(b.purpose, '') AS purpose, b.section,
		COALESCE(b.material_id, 0) AS material_id,
		COALESCE(CAST(b.fabric_weight_gsm AS CHAR), '') AS line_weight_gsm,
		COALESCE(b.fabric_direction, '') AS line_direction,
		COALESCE(CAST(COALESCE(fa.weight_gsm, m.fabric_weight_gsm) AS CHAR), '') AS weight_gsm,
		COALESCE(fa.fabric_direction, '') AS fabric_direction,
		COALESCE(CAST(fa.shrinkage_pct AS CHAR), '') AS shrinkage_pct
		FROM tech_card_bom_item b
		LEFT JOIN material m ON m.id = b.material_id
		LEFT JOIN material_fabric_attr fa ON fa.material_id = b.material_id
		WHERE b.tech_card_id = :id AND `+rollGoodsSectionInOn("b"),
		rollGoodsSectionArgs(map[string]any{"id": slot.TechCardId}))
	if err != nil {
		return src, fmt.Errorf("load cloth form fabric of tech card %d: %w", slot.TechCardId, err)
	}
	for _, l := range fabric {
		src.Fabric = append(src.Fabric, entity.ClothFormFabricSource{
			LineKey: l.LineKey, Purpose: l.Purpose, Section: l.Section, MaterialId: l.MaterialId,
			Physics: []string{l.LineWeight, l.LineNap, l.WeightGsm, l.Direction, l.Shrinkage},
		})
	}

	src.Mannequin = entity.ClothFormMannequinSource{ModelId: slot.ModelId}
	if slot.ModelId > 0 {
		m, err := storeutil.QueryNamedOne[struct {
			Gender     string `db:"gender"`
			PoseSchema int    `db:"pose_schema"`
			PoseSHA256 string `db:"pose_sha256"`
		}](ctx, db, `
			SELECT COALESCE(m.gender, '') AS gender, COALESCE(p.schema_version, 0) AS pose_schema,
			       COALESCE(p.canonical_sha256, '') AS pose_sha256
			FROM model m LEFT JOIN model_mannequin_pose p ON p.model_id = m.id
			WHERE m.id = :model`, args)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return src, entity.NewFieldViolation("model_id", "model_not_found", "", "0 is the default mannequin")
			}
			return src, fmt.Errorf("load cloth form mannequin %d: %w", slot.ModelId, err)
		}
		meas, err := storeutil.QueryListNamed[struct {
			Name  string `db:"measurement_name"`
			Value int    `db:"measurement_value_mm"`
		}](ctx, db, `SELECT measurement_name, measurement_value_mm FROM model_measurement WHERE model_id = :model`, args)
		if err != nil {
			return src, fmt.Errorf("load cloth form mannequin %d measurements: %w", slot.ModelId, err)
		}
		src.Mannequin.Gender, src.Mannequin.PoseSchema, src.Mannequin.PoseSHA256 = m.Gender, m.PoseSchema, m.PoseSHA256
		src.Mannequin.Measurements = make(map[string]int, len(meas))
		for _, x := range meas {
			src.Mannequin.Measurements[x.Name] = x.Value
		}
	}
	return src, nil
}

// answeredPieceFusing gives a piece the answer does not fuse the fusing of an unfused row: the read
// repair un-fuses a piece whose interlining dangles while its row still says fused. The digest query
// reads every fusing column of an unfused row as "" (fused itself as "0"), so a piece the repair
// un-fused and the same piece once a save has written it hash alike.
func answeredPieceFusing(pieces []entity.ClothFormPieceSource, card *entity.TechCard) {
	fused := make(map[string]bool, len(card.Pieces))
	for _, p := range card.Pieces {
		fused[p.LineKey] = p.Fused
	}
	for i := range pieces {
		p := &pieces[i]
		if f, ok := fused[p.LineKey]; !ok || f || len(p.Fusing) == 0 || p.Fusing[0] != "1" {
			continue
		}
		unfused := make([]string, len(p.Fusing))
		unfused[0] = "0"
		p.Fusing = unfused
	}
}

// answeredSheets returns the sheets and DXF block links of a card read's answer as the rows
// scopeSheetRefs and scopeBlockRefs read (NULLs as ""), and the sha256 of every sheet by line_key.
func answeredSheets(card *entity.TechCard) ([]patternSheetRow, []pieceBlockRow, map[string]string) {
	sheets := make([]patternSheetRow, 0, len(card.Patterns))
	shas := make(map[string]string, len(card.Patterns))
	for _, p := range card.Patterns {
		sheets = append(sheets, patternSheetRow{
			LineKey: p.LineKey, URL: p.URL, Version: p.Version,
			BomLineKey: p.BomLineKey.String, FabricPurpose: p.FabricPurpose.String,
		})
		if p.LineKey != "" {
			shas[p.LineKey] = p.SHA256.String
		}
	}
	blocks := make([]pieceBlockRow, 0, len(card.PieceDxfAliases))
	for _, a := range card.PieceDxfAliases {
		blocks = append(blocks, pieceBlockRow{
			BomLineKey: a.BomLineKey, FabricPurpose: a.FabricPurpose,
			BlockName: a.BlockName, PieceLineKey: a.PieceLineKey,
		})
	}
	return sheets, blocks, shas
}

// clothFormFusingInsetDefaultMm is the inset a fused piece with no inset of its own is cut with
// (TechCardPiece.FusingInsetMm: NULL means 3 mm), written into the digest query as a literal.
const clothFormFusingInsetDefaultMm = "3"

// The other two silent fallbacks of a fused piece (0427): a fusible grain left empty is the piece's
// own grain, darts left empty are cut out. The digest hashes the grain the interlining is cut on and
// the dart treatment used, so an empty column and its spelled-out value hash alike.
const (
	clothFormFusingGrainAsPiece = "as_piece"
	clothFormFusingDartsDefault = "cut"
)

// soleInterliningLineKey is the line_key of the card's only interlining BOM line, or "" when it has
// none or several — the line a fused piece with no interlining chosen reads.
func soleInterliningLineKey(ctx context.Context, db dependency.DB, techCardID int) (string, error) {
	keys, err := storeutil.QueryListNamed[struct {
		LineKey string `db:"line_key"`
	}](ctx, db, `SELECT COALESCE(line_key, '') AS line_key FROM tech_card_bom_item
		WHERE tech_card_id = :id AND section = :interlining`,
		map[string]any{"id": techCardID, "interlining": string(entity.BomSectionInterlining)})
	if err != nil {
		return "", fmt.Errorf("load interlining lines of tech card %d: %w", techCardID, err)
	}
	if len(keys) != 1 {
		return "", nil
	}
	return keys[0].LineKey, nil
}
