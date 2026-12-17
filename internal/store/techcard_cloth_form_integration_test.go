package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// cfRTPayload is a valid three-vertex shape; seed makes the bytes differ between saves.
func cfRTPayload(seed float32) entity.ClothFormPayload {
	f32 := func(vals ...float32) []byte {
		b := make([]byte, 4*len(vals))
		for i, v := range vals {
			binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(v))
		}
		return b
	}
	tri := make([]byte, 12)
	binary.LittleEndian.PutUint32(tri[4:], 1)
	binary.LittleEndian.PutUint32(tri[8:], 2)
	return entity.ClothFormPayload{
		FormatVersion: entity.ClothFormFormatV1, VertexCount: 3, TriangleCount: 1,
		Positions: f32(seed, 1, 0, 0.5, 1, seed, 0.5, 1.5, 0),
		Flat:      f32(0, 0, 0.5, 0, 0.5, 0.5),
		Triangles: tri,
		Panels:    []entity.ClothFormPanel{{Id: "BP", VertexStart: 0, VertexCount: 3}},
		Settle:    cfRTRest(0.5, 0.3),
	}
}

func cfRTRest(thresholdMm, residualMm float64) entity.ClothFormSettle {
	return entity.ClothFormSettle{Reason: entity.ClothFormSettleRest, ThresholdMm: thresholdMm, WindowSteps: 12, Steps: 300, ResidualMm: residualMm}
}

func cfRTReason(t *testing.T, err error) string {
	t.Helper()
	var ve *entity.ValidationError
	require.ErrorAs(t, err, &ve)
	return ve.Reason
}

// TestTechCardClothFormRoundTrip drives tech_card_cloth_form (0497) through the real store: the
// server digest over the real tables, the save token read with the card in one snapshot, save →
// fresh, a sheet edit → stale with the reason, a save on an old token accepted as stale, a rest
// replacing a rest and a step limit never replacing one, the fresh row preferred over a newer stale
// one, the per-slot cap that never drops today's row, a structure edit → none and the old token
// refused, the undo making the old rows current again, the fit-model slot apart from the default
// mannequin, the review's false-fresh cases (a sheet's bytes, an ungraded piece, the fusing width and
// the seam allowance it falls back to, a strip's seam length, the catalogue fabric's weight, a
// strip's width and cut length, A → B → A) reading stale, a fused piece's defaults spelled out moving
// nothing, the token naming the card as the read repairs it (a dangling interlining), a size outside
// the range refused, and the cascade.
//
// SAFE ONLY against a local container DSN or CI — see mysql_test.go.
func TestTechCardClothFormRoundTrip(t *testing.T) {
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

	// A binding strip cut from the card's first BOM line, with a typed cut length for size A: its
	// width and length shape the drape.
	var bomID int
	require.NoError(t, testDB.QueryRowContext(ctx, "SELECT MIN(id) FROM tech_card_bom_item WHERE tech_card_id = ?", fx.cardID).Scan(&bomID))
	stripRes, err := testDB.ExecContext(ctx,
		"INSERT INTO tech_card_cut_strip (tech_card_id, bom_item_id, line_key, length_mode, width_mm, qty) VALUES (?, ?, ?, 'per_size', 30, 1)",
		fx.cardID, bomID, "01JCFRTS"+strings.Repeat("0", 17)+"1")
	require.NoError(t, err)
	stripID, err := stripRes.LastInsertId()
	require.NoError(t, err)
	_, err = testDB.ExecContext(ctx, "INSERT INTO tech_card_cut_strip_size (strip_id, size_id, manual_cut_mm) VALUES (?, ?, 600)", stripID, fx.sizeA)
	require.NoError(t, err)
	// Inputs owned by the new dedicated rows: both start with their nullable value unset so the
	// staleness checks below prove explicit defaults hash differently from NULL.
	const clothFoldKey = "01JCF0D0000000000000000001"
	_, _, err = T.UpsertTechCardPieceFolds(ctx, entity.TechCardPieceFoldsWrite{TechCardId: fx.cardID, By: "ann",
		Folds: []entity.TechCardPieceFoldInput{{
			FoldKey: clothFoldKey, PieceLineKey: rtPieceBack, Seq: 1,
			Kind: entity.TechCardPieceFoldInward, Source: entity.TechCardPieceFoldSourceOwner,
			Line:   []entity.TechCardSeamSample{{U: 0, V: .2}, {U: 1, V: .2}},
			FlipAt: entity.TechCardSeamSample{U: .5, V: .1},
		}}})
	require.NoError(t, err)
	_, err = T.SetTechCardPieceCloth(ctx, entity.TechCardPieceClothWrite{TechCardId: fx.cardID, By: "ann",
		Pieces: []entity.TechCardPieceClothInput{{PieceLineKey: rtPieceBack,
			Interlining: entity.TechCardPieceInterliningMedium}}})
	require.NoError(t, err)

	slot := entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: fx.sizeA}
	b1 := entity.ClothFormBuild{SolverVersion: "rt-solver-1", Mesher: "m1", FabricByPanel: map[string]string{"BP": "melton"}}
	read := func(s entity.ClothFormSlot, b entity.ClothFormBuild) entity.ClothFormResult {
		t.Helper()
		res, err := T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: s, Build: b})
		require.NoError(t, err)
		return res
	}
	// The save token comes with the card and the fit model, in the same snapshot; reads answer with
	// the state id.
	input := func(s entity.ClothFormSlot) entity.ClothFormCardInput {
		t.Helper()
		tc, in, err := T.GetTechCardWithClothFormInput(ctx, s.TechCardId, s)
		require.NoError(t, err)
		require.Equal(t, s.TechCardId, tc.Id)
		return in
	}
	tok := func(s entity.ClothFormSlot) string {
		t.Helper()
		return input(s).Token
	}
	digestOf := func(token string) entity.ClothFormDigest {
		t.Helper()
		_, d, err := entity.ParseClothFormToken(token)
		require.NoError(t, err)
		return d
	}
	stateOf := func(s entity.ClothFormSlot, token string) string { return digestOf(token).StateId(s) }
	saveSettled := func(s entity.ClothFormSlot, b entity.ClothFormBuild, token string, seed float32, st entity.ClothFormSettle) (entity.ClothFormResult, error) {
		form := cfRTPayload(seed)
		form.Settle = st
		return T.SaveTechCardClothForm(ctx, entity.ClothFormSave{Slot: s, Build: b, ComputedOnToken: token, Form: form, By: "ann"})
	}
	save := func(s entity.ClothFormSlot, b entity.ClothFormBuild, token string, seed float32) (entity.ClothFormResult, error) {
		return saveSettled(s, b, token, seed, cfRTRest(0.5, 0.3))
	}
	rows := func(s entity.ClothFormSlot) int {
		var n int
		require.NoError(t, testDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM tech_card_cloth_form WHERE tech_card_id = ? AND size_id = ? AND model_key = ?",
			s.TechCardId, s.SizeId, s.ModelId).Scan(&n))
		return n
	}
	bumpSheet := func() {
		_, err := testDB.ExecContext(ctx,
			"UPDATE tech_card_size_pattern SET version = version + 1 WHERE tech_card_id = ? AND line_key = ?",
			fx.cardID, rtSheetGraded)
		require.NoError(t, err)
	}
	cardBefore, err := T.GetTechCardById(ctx, fx.cardID)
	require.NoError(t, err)

	// ── nothing stored: none; the card read carries today's token for the client to compute on ──
	r0 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateNone, r0.State)
	require.Nil(t, r0.Form)
	t0 := tok(slot)
	tokSlot, tok0, err := entity.ParseClothFormToken(t0)
	require.NoError(t, err)
	require.Equal(t, slot, tokSlot)
	require.Equal(t, r0.CurrentToken, stateOf(slot, t0), "the read's state id and the card's token name one digest")
	require.Equal(t, t0, tok(slot), "the digest is stable across reads")
	require.Equal(t, r0.CurrentToken, read(slot, b1).CurrentToken)
	_, err = save(slot, b1, r0.CurrentToken, 0.25)
	require.Equal(t, "invalid_token", cfRTReason(t, err), "a state id is not a save token")

	// ── save on today's token → fresh; the bytes come back byte for byte ──
	s1, err := save(slot, b1, t0, 0.25)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, s1.State)
	require.NotNil(t, s1.Form)
	require.Empty(t, s1.Form.Form.Positions, "the save answer carries no bytes")
	r1 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, r1.State)
	require.Equal(t, r0.CurrentToken, r1.FormToken)
	want := cfRTPayload(0.25)
	require.Equal(t, want.Positions, r1.Form.Form.Positions)
	require.Equal(t, want.Flat, r1.Form.Form.Flat)
	require.Equal(t, want.Triangles, r1.Form.Form.Triangles)
	require.Equal(t, want.Panels, r1.Form.Form.Panels)
	require.Equal(t, 3, r1.Form.Form.VertexCount)
	require.Equal(t, "melton", r1.Form.Build.FabricByPanel["BP"])
	require.Equal(t, "ann", r1.Form.SavedBy)
	require.Equal(t, want.Bytes(), r1.Form.PayloadBytes)
	require.Equal(t, cfRTRest(0.5, 0.3), r1.Form.Form.Settle, "how the shape was obtained comes back as saved")
	require.False(t, s1.KeptExisting)

	// ── another build reads the same row as stale(build) ──
	b2 := b1
	b2.SolverVersion = "rt-solver-2"
	rb := read(slot, b2)
	require.Equal(t, entity.ClothFormStateStale, rb.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartBuild}, rb.StaleReasons)

	// ── a sheet re-upload: stale(pattern), a new token ──
	bumpSheet()
	r2 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateStale, r2.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartPattern}, r2.StaleReasons)
	require.NotEqual(t, r0.CurrentToken, r2.CurrentToken)
	t2 := tok(slot)
	require.Equal(t, r2.CurrentToken, stateOf(slot, t2))
	tok1 := digestOf(t2)
	require.Equal(t, tok0.Structure, tok1.Structure, "a sheet edit does not move the structure")

	// A save computed on the old token is accepted and marked stale, not thrown away.
	s2, err := save(slot, b1, t0, 0.5)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateStale, s2.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartPattern}, s2.StaleReasons)
	require.Equal(t, r2.CurrentToken, s2.CurrentToken)
	require.Equal(t, 1, rows(slot), "the same input twice is one row, the newer bytes win")
	require.Equal(t, cfRTPayload(0.5).Positions, read(slot, b1).Form.Form.Positions)

	// ── the same input again: a step limit never replaces a rest; a later rest replaces it ──
	limit := entity.ClothFormSettle{Reason: entity.ClothFormSettleStepLimit, ThresholdMm: 0.5, WindowSteps: 12, Steps: 480, ResidualMm: 0.1}
	k, err := saveSettled(slot, b1, t0, 0.6, limit)
	require.NoError(t, err)
	require.True(t, k.KeptExisting, "a step limit must not replace rest(0.5, 0.3)")
	require.Equal(t, cfRTRest(0.5, 0.3), k.Form.Form.Settle, "the answer describes the kept shape")
	require.Equal(t, s2.Form.SavedAt, k.Form.SavedAt, "the kept row is untouched")
	got := read(slot, b1).Form.Form
	require.Equal(t, cfRTPayload(0.5).Positions, got.Positions)
	require.Equal(t, cfRTRest(0.5, 0.3), got.Settle)
	// No record wins forever: a rest with a larger residual move still replaces the rest.
	k, err = saveSettled(slot, b1, t0, 0.7, cfRTRest(0.5, 0.35))
	require.NoError(t, err)
	require.False(t, k.KeptExisting)
	require.Equal(t, cfRTRest(0.5, 0.35), k.Form.Form.Settle)
	got = read(slot, b1).Form.Form
	require.Equal(t, cfRTPayload(0.7).Positions, got.Positions)
	require.Equal(t, cfRTRest(0.5, 0.35), got.Settle)
	require.Equal(t, 1, rows(slot))
	// A rest whose last move is not below its threshold, or a threshold out of bounds, is refused.
	_, err = saveSettled(slot, b1, t0, 0.7, cfRTRest(0.5, 0.5))
	require.Equal(t, "not_at_rest", cfRTReason(t, err))
	_, err = saveSettled(slot, b1, t0, 0.7, cfRTRest(1e-300, 1e-301))
	require.Equal(t, "out_of_range", cfRTReason(t, err))

	// Recomputed on today's token → fresh; then a late save from another tab on the old token is
	// newer but stale, and the read still prefers the fresh one.
	s3, err := save(slot, b1, t2, 0.75)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, s3.State)
	late, err := saveSettled(slot, b1, t0, 0.8, cfRTRest(0.1, 0.05)) // a rest replaces a rest, so it is newer
	require.NoError(t, err)
	require.False(t, late.KeptExisting)
	r3 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, r3.State)
	require.Equal(t, cfRTPayload(0.75).Positions, r3.Form.Form.Positions)

	// ── the cap: three per slot, and today's row is never the one dropped ──
	tokens := []string{t0, t2}
	for range 3 {
		bumpSheet()
		tokens = append(tokens, tok(slot))
	}
	today := tokens[len(tokens)-1]
	_, err = save(slot, b1, today, 1)
	require.NoError(t, err)
	for i, tok := range tokens[:len(tokens)-1] {
		_, err = save(slot, b1, tok, float32(i)+2)
		require.NoError(t, err)
	}
	require.Equal(t, entity.ClothFormKeepVersions, rows(slot))
	rc := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, rc.State, "the stale saves that came after it did not push today's shape out")
	require.Equal(t, stateOf(slot, today), rc.FormToken)

	// ── a confirmed seam moves the structure: no usable shape, the old token is refused ──
	seamKey := "01JCFRT" + strings.Repeat("0", 18) + "1"
	anchor := func(piece string) entity.TechCardSeamAnchor {
		return entity.TechCardSeamAnchor{
			PieceLineKey: piece,
			Samples:      []entity.TechCardSeamSample{{U: 0, V: 0}, {U: 0.25, V: 0.1}, {U: 0.5, V: 0.2}, {U: 0.75, V: 0.3}, {U: 1, V: 0.4}},
			PerimShare:   0.125, LenMm: 142.5,
		}
	}
	_, _, err = T.UpsertTechCardSeams(ctx, entity.TechCardSeamsWrite{TechCardId: fx.cardID, By: "ann", Seams: []entity.TechCardSeamInput{{
		SeamKey: seamKey, Status: entity.TechCardSeamConfirmed, Kind: entity.TechCardSeamKindEdge,
		Direction: entity.TechCardSeamReversed, Source: entity.TechCardSeamSourceGraph,
		SideA: []entity.TechCardSeamAnchor{anchor(rtPieceFront)}, SideB: []entity.TechCardSeamAnchor{anchor(rtPieceBack)},
	}}})
	require.NoError(t, err)
	rs := read(slot, b1)
	require.Equal(t, entity.ClothFormStateNone, rs.State)
	require.Nil(t, rs.Form)
	_, err = save(slot, b1, today, 9)
	require.ErrorIs(t, err, entity.ErrClothFormStructureMoved)
	require.Equal(t, entity.ClothFormKeepVersions, rows(slot), "a refused save writes nothing and drops nothing")

	// The undo makes the kept rows current again: nothing was deleted for being unusable.
	_, _, err = T.DeleteTechCardSeams(ctx, fx.cardID, []string{seamKey})
	require.NoError(t, err)
	ru := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, ru.State)
	require.Equal(t, stateOf(slot, today), ru.CurrentToken)

	// ── the fit model is its own slot; its measurements are its own part ──
	res, err := testDB.ExecContext(ctx, "INSERT INTO model (name, gender) VALUES (?, 'female')", "RT cloth model")
	require.NoError(t, err)
	modelID64, err := res.LastInsertId()
	require.NoError(t, err)
	modelID := int(modelID64)
	t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), "DELETE FROM model WHERE id = ?", modelID) })
	_, err = testDB.ExecContext(ctx, "INSERT INTO model_measurement (model_id, measurement_name, measurement_value_mm) VALUES (?, 'chest', 880)", modelID)
	require.NoError(t, err)

	mslot := slot
	mslot.ModelId = modelID
	rm := read(mslot, b1)
	require.Equal(t, entity.ClothFormStateNone, rm.State, "the default mannequin's shape is not the model's")
	// The measurements and the pose hash the client drapes on come in the token's answer, so the
	// token names them; the default mannequin is a client constant and comes with nothing.
	fitIn := input(mslot)
	mt := fitIn.Token
	require.Equal(t, entity.ClothFormMannequinSource{ModelId: modelID, Gender: "female",
		Measurements: map[string]int{"chest": 880}}, fitIn.Mannequin)
	require.Equal(t, entity.ClothFormMannequinSource{}, input(slot).Mannequin)
	require.Equal(t, rm.CurrentToken, stateOf(mslot, mt))
	// One snapshot: the measurements handed out are exactly the ones hashed into the token.
	mannequinPart := func(m entity.ClothFormMannequinSource) string {
		return entity.ClothFormSources{Mannequin: m}.Digest().Mannequin
	}
	require.Equal(t, mannequinPart(fitIn.Mannequin), digestOf(mt).Mannequin)
	mtok, dtok := digestOf(mt), digestOf(today)
	require.NotEqual(t, dtok.Mannequin, mtok.Mannequin)
	require.Equal(t, dtok.Pattern, mtok.Pattern)
	_, err = save(mslot, b1, mt, 3)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, read(mslot, b1).State)
	_, err = testDB.ExecContext(ctx, "UPDATE model_measurement SET measurement_value_mm = 900 WHERE model_id = ?", modelID)
	require.NoError(t, err)
	fitIn2 := input(mslot)
	require.Equal(t, map[string]int{"chest": 900}, fitIn2.Mannequin.Measurements, "the new measurement, with its token")
	require.Equal(t, mannequinPart(fitIn2.Mannequin), digestOf(fitIn2.Token).Mannequin)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartMannequin}, digestOf(fitIn2.Token).Moved(digestOf(mt)))
	rm2 := read(mslot, b1)
	require.Equal(t, entity.ClothFormStateStale, rm2.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartMannequin}, rm2.StaleReasons)
	require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State, "a model edit does not touch the default mannequin")

	// ── every input the drape depends on moves the token: the review's false-fresh cases now
	// read stale, and the undo is fresh again ──
	require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State)
	exec := func(q string, args ...any) func() {
		return func() {
			t.Helper()
			_, err := testDB.ExecContext(ctx, q, args...)
			require.NoError(t, err)
		}
	}
	// The edit moves exactly its own part of the digest, and the stored shape reads stale. (The read
	// then answers with the newest usable row, whose reasons also count its own older input, so the
	// part is checked on the digest, not on the read's reasons.)
	expectStale := func(what string, part entity.ClothFormPart, edit, undo func()) {
		t.Helper()
		before := tok(slot)
		edit()
		after := tok(slot)
		require.Equal(t, []entity.ClothFormPart{part}, digestOf(after).Moved(digestOf(before)), what)
		r := read(slot, b1)
		require.Equal(t, entity.ClothFormStateStale, r.State, what)
		require.Contains(t, r.StaleReasons, part, what)
		undo()
		require.Equal(t, before, tok(slot), what+": the undo restores the token")
		require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State, what+": the undo is fresh again")
	}
	expectStale("an explicit fold angle default after NULL", entity.ClothFormPartFolds,
		exec("UPDATE tech_card_piece_fold SET angle_deg = 0 WHERE tech_card_id = ? AND fold_key = ?", fx.cardID, clothFoldKey),
		exec("UPDATE tech_card_piece_fold SET angle_deg = NULL WHERE tech_card_id = ? AND fold_key = ?", fx.cardID, clothFoldKey))
	expectStale("an explicit piece layer zero after NULL", entity.ClothFormPartFabric,
		exec("UPDATE tech_card_piece_cloth SET layer = 0 WHERE tech_card_id = ? AND piece_line_key = ?", fx.cardID, rtPieceBack),
		exec("UPDATE tech_card_piece_cloth SET layer = NULL WHERE tech_card_id = ? AND piece_line_key = ?", fx.cardID, rtPieceBack))
	var sheetSHA sql.NullString
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT sha256 FROM tech_card_size_pattern WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtSheetGraded).Scan(&sheetSHA))
	expectStale("the same url and version, other bytes", entity.ClothFormPartPattern,
		exec("UPDATE tech_card_size_pattern SET sha256 = ? WHERE tech_card_id = ? AND line_key = ?", strings.Repeat("b", 64), fx.cardID, rtSheetGraded),
		exec("UPDATE tech_card_size_pattern SET sha256 = ? WHERE tech_card_id = ? AND line_key = ?", sheetSHA, fx.cardID, rtSheetGraded))
	ungraded := func(v int) func() {
		return exec("UPDATE tech_card_piece SET ungraded = ? WHERE tech_card_id = ? AND line_key = ?", v, fx.cardID, rtPieceFront)
	}
	expectStale("a piece declared ungraded", entity.ClothFormPartPattern, ungraded(1), ungraded(0))
	expectStale("a wider fusing strip", entity.ClothFormPartFabric,
		exec("UPDATE tech_card_piece SET fusing_width_mm = fusing_width_mm + 1 WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront),
		exec("UPDATE tech_card_piece SET fusing_width_mm = fusing_width_mm - 1 WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront))
	expectStale("a wider binding strip", entity.ClothFormPartPattern,
		exec("UPDATE tech_card_cut_strip SET width_mm = width_mm + 5 WHERE id = ?", stripID),
		exec("UPDATE tech_card_cut_strip SET width_mm = width_mm - 5 WHERE id = ?", stripID))
	expectStale("a longer typed cut of this size", entity.ClothFormPartPattern,
		exec("UPDATE tech_card_cut_strip_size SET manual_cut_mm = 610 WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA),
		exec("UPDATE tech_card_cut_strip_size SET manual_cut_mm = 600 WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA))

	// Resolved values, not raw columns (second review): what a fallback resolves to moves the panel
	// though no column of the piece or the strip changed. Each case saves a fresh shape on its setup
	// first, and the card as it was gets a fresh shape again afterwards.
	freshOn := func(what string, seed float32) {
		t.Helper()
		r, err := save(slot, b1, tok(slot), seed)
		require.NoError(t, err, what)
		require.Equal(t, entity.ClothFormStateFresh, r.State, what)
	}
	var fusingWidth, cardAllowance sql.NullString
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT CAST(fusing_width_mm AS CHAR) FROM tech_card_piece WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront).Scan(&fusingWidth))
	require.True(t, fusingWidth.Valid, "the fixture's front piece is a fusing strip with a width of its own")
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT CAST(required_seam_allowance_mm AS CHAR) FROM tech_card WHERE id = ?", fx.cardID).Scan(&cardAllowance))
	exec("UPDATE tech_card_piece SET fusing_width_mm = NULL WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront)()
	exec("UPDATE tech_card SET required_seam_allowance_mm = 10 WHERE id = ?", fx.cardID)()
	freshOn("a fusing strip on the card's seam allowance", 11)
	expectStale("the card seam allowance a fusing strip with no width of its own falls back to", entity.ClothFormPartFabric,
		exec("UPDATE tech_card SET required_seam_allowance_mm = 12 WHERE id = ?", fx.cardID),
		exec("UPDATE tech_card SET required_seam_allowance_mm = 10 WHERE id = ?", fx.cardID))
	exec("UPDATE tech_card SET required_seam_allowance_mm = ? WHERE id = ?", cardAllowance, fx.cardID)()
	exec("UPDATE tech_card_piece SET fusing_width_mm = ? WHERE tech_card_id = ? AND line_key = ?", fusingWidth, fx.cardID, rtPieceFront)()

	// An empty fusible grain is the piece's own grain, empty darts are cut out, an empty net flag is
	// false: spelling a default out moves nothing, since the digest holds what the fallback gives.
	var fusingGrain, fusingDarts, fusingNet sql.NullString
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT fusing_grain, fusing_darts, CAST(fusing_inset_net AS CHAR) FROM tech_card_piece WHERE tech_card_id = ? AND line_key = ?",
		fx.cardID, rtPieceFront).Scan(&fusingGrain, &fusingDarts, &fusingNet))
	setDefaults := func(grain, darts, net any) {
		exec("UPDATE tech_card_piece SET fusing_grain = ?, fusing_darts = ?, fusing_inset_net = ? WHERE tech_card_id = ? AND line_key = ?",
			grain, darts, net, fx.cardID, rtPieceFront)()
	}
	setDefaults(nil, nil, nil)
	silent := tok(slot)
	setDefaults("as_piece", "cut", false)
	require.Equal(t, silent, tok(slot), "the defaults spelled out")
	setDefaults("lengthwise", "cut", nil)
	require.Equal(t, silent, tok(slot), "the piece's own grain spelled out")
	setDefaults("bias", nil, nil)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartFabric}, digestOf(tok(slot)).Moved(digestOf(silent)), "a grain of its own")
	setDefaults(fusingGrain, fusingDarts, fusingNet)

	// A strip cut from its seam: the length is seam_mm × fit + overlap, and no column of the strip
	// itself changes when the seam gets longer. (The seam key names no seam row, which keeps the
	// length computed — a stale seam would make it unknown.)
	exec("UPDATE tech_card_cut_strip SET length_mode = 'from_seam', seam_key = ? WHERE id = ?", "01JCFRTZ"+strings.Repeat("0", 17)+"9", stripID)()
	exec("UPDATE tech_card_cut_strip_size SET manual_cut_mm = NULL, seam_mm = 600 WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA)()
	freshOn("a strip cut from its seam", 12)
	expectStale("a longer seam the strip is cut from", entity.ClothFormPartPattern,
		exec("UPDATE tech_card_cut_strip_size SET seam_mm = 700 WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA),
		exec("UPDATE tech_card_cut_strip_size SET seam_mm = 600 WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA))
	exec("UPDATE tech_card_cut_strip SET length_mode = 'per_size', seam_key = NULL WHERE id = ?", stripID)()
	exec("UPDATE tech_card_cut_strip_size SET manual_cut_mm = 600, seam_mm = NULL WHERE strip_id = ? AND size_id = ?", stripID, fx.sizeA)()
	freshOn("the card as it was", 13)

	// The catalogue fabric the card cuts from gets heavier: the drape changes, the card does not. The
	// fixture's material has no typed fabric attributes, so its own weight column is the one resolved.
	var onCard int
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tech_card_bom_item b JOIN material m ON m.id = b.material_id LEFT JOIN material_fabric_attr fa ON fa.material_id = m.id WHERE b.tech_card_id = ? AND m.id = ? AND m.fabric_weight_gsm IS NOT NULL AND fa.material_id IS NULL",
		fx.cardID, fx.fabricMat).Scan(&onCard))
	require.NotZero(t, onCard, "the fixture cuts from a catalogue fabric weighed on the material itself")
	expectStale("a heavier catalogue fabric", entity.ClothFormPartFabric,
		exec("UPDATE material SET fabric_weight_gsm = fabric_weight_gsm + 10 WHERE id = ?", fx.fabricMat),
		exec("UPDATE material SET fabric_weight_gsm = fabric_weight_gsm - 10 WHERE id = ?", fx.fabricMat))
	expectStale("the line's own fabric weight", entity.ClothFormPartFabric,
		exec("UPDATE tech_card_bom_item SET fabric_weight_gsm = fabric_weight_gsm + 10 WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtLineShell),
		exec("UPDATE tech_card_bom_item SET fabric_weight_gsm = fabric_weight_gsm - 10 WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtLineShell))

	// A → B → A: the client computes on B with B's token from the same answer; the card goes back
	// to A; the save is stale, not passed off as fresh on A's equal content.
	tokA := tok(slot)
	ungraded(1)()
	tokB := tok(slot)
	require.NotEqual(t, tokA, tokB)
	ungraded(0)()
	require.Equal(t, tokA, tok(slot), "back on A, A's token")
	sb, err := save(slot, b1, tokB, 4)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateStale, sb.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartPattern}, sb.StaleReasons)
	rab := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, rab.State, "the fresh shape stays the one read")
	require.Equal(t, stateOf(slot, tokA), rab.FormToken)

	// ── the token names the card as the read answers it (re-review): a piece whose interlining
	// points at a line that is not an interlining is a dangling reference, and every card read drops
	// it from the answer — the piece's fusing, and the sheets bound to that line — while the rows
	// stay. The token, the cloth-form read and the save all hash that repaired answer. ──
	answer := func() (*entity.TechCard, entity.ClothFormCardInput) {
		t.Helper()
		tc, in, err := T.GetTechCardWithClothFormInput(ctx, slot.TechCardId, slot)
		require.NoError(t, err)
		return tc, in
	}
	var shellID int
	var frontFusing, uniLine sql.NullString
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT id FROM tech_card_bom_item WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtLineShell).Scan(&shellID))
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT CAST(fusing_bom_item_id AS CHAR) FROM tech_card_piece WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront).Scan(&frontFusing))
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT bom_line_key FROM tech_card_size_pattern WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtSheetUni).Scan(&uniLine))
	// Setup: the ungraded sheet is bound to the shell line as well (its purpose still decides its
	// scope), so the repair has a sheet to drop.
	exec("UPDATE tech_card_size_pattern SET bom_line_key = ? WHERE tech_card_id = ? AND line_key = ?", rtLineShell, fx.cardID, rtSheetUni)()
	freshOn("a sheet bound to the shell line", 14)
	hasSheet := func(tc *entity.TechCard, key string) bool {
		for _, p := range tc.Patterns {
			if p.LineKey == key {
				return true
			}
		}
		return false
	}
	frontOf := func(tc *entity.TechCard) entity.TechCardPiece {
		for _, p := range tc.Pieces {
			if p.LineKey == rtPieceFront {
				return p
			}
		}
		t.Fatalf("no front piece")
		return entity.TechCardPiece{}
	}
	cleanCard, cleanIn := answer()
	require.True(t, hasSheet(cleanCard, rtSheetUni) && frontOf(cleanCard).Fused, "the clean answer is the stored card")
	require.Contains(t, cleanIn.FusingWidthMm, rtPieceFront, "a strip-fused piece comes with its resolved width")
	clean := cleanIn.Token

	exec("UPDATE tech_card_piece SET fusing_bom_item_id = ? WHERE tech_card_id = ? AND line_key = ?", shellID, fx.cardID, rtPieceFront)()
	brokenCard, brokenIn := answer()
	require.False(t, frontOf(brokenCard).Fused, "the answer drops the dangling fusing")
	require.False(t, hasSheet(brokenCard, rtSheetUni), "and the sheets of the line it pointed at")
	require.NotContains(t, brokenIn.FusingWidthMm, rtPieceFront, "no width for a piece the answer does not fuse")
	broken := brokenIn.Token
	// The sheet the answer dropped moves the pattern part, the fusing it dropped moves the fabric part.
	require.ElementsMatch(t, []entity.ClothFormPart{entity.ClothFormPartPattern, entity.ClothFormPartFabric},
		digestOf(broken).Moved(digestOf(clean)))
	require.Equal(t, broken, tok(slot), "the repaired answer hashes the same on every read")
	rBroken := read(slot, b1)
	require.Equal(t, stateOf(slot, broken), rBroken.CurrentToken, "the cloth-form read hashes the same repaired answer")
	require.Equal(t, entity.ClothFormStateStale, rBroken.State, "the shape computed on the clean answer is stale")
	sc, err := save(slot, b1, clean, 15)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateStale, sc.State, "a save on the clean token lands stale")
	require.Equal(t, stateOf(slot, broken), sc.CurrentToken, "the save hashes the same repaired answer")
	sr, err := save(slot, b1, broken, 16)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, sr.State, "a shape computed on the repaired answer is fresh")
	exec("UPDATE tech_card_piece SET fusing_bom_item_id = ? WHERE tech_card_id = ? AND line_key = ?", frontFusing, fx.cardID, rtPieceFront)()
	require.Equal(t, clean, tok(slot), "the undo restores the clean token")
	require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State, "and the clean shape is fresh again")
	exec("UPDATE tech_card_size_pattern SET bom_line_key = ? WHERE tech_card_id = ? AND line_key = ?", uniLine, fx.cardID, rtSheetUni)()
	freshOn("the card as it was", 17)

	// ── refusals: the field is named; a missing card is NotFound ──
	var sizeOut int
	require.NoError(t, testDB.QueryRowContext(ctx, "SELECT MIN(id) FROM size WHERE id > ?", fx.sizeB).Scan(&sizeOut))
	require.NotZero(t, sizeOut)
	outSlot := entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: sizeOut}
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: outSlot, Build: b1})
	require.Equal(t, "size_not_in_range", cfRTReason(t, err), "a size outside the card's range")
	_, _, err = T.GetTechCardWithClothFormInput(ctx, fx.cardID, outSlot)
	require.Equal(t, "size_not_in_range", cfRTReason(t, err))
	_, err = save(outSlot, b1, dtok.Token(outSlot), 1)
	require.Equal(t, "size_not_in_range", cfRTReason(t, err))
	require.Equal(t, 0, rows(outSlot))
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: 999999}, Build: b1})
	require.Equal(t, "size_not_found", cfRTReason(t, err))
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: fx.sizeA, ModelId: 999999}, Build: b1})
	require.Equal(t, "model_not_found", cfRTReason(t, err))
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: 999999999, SizeId: fx.sizeA}, Build: b1})
	require.ErrorIs(t, err, sql.ErrNoRows)
	gone := entity.ClothFormSlot{TechCardId: 999999999, SizeId: fx.sizeA}
	_, err = save(gone, b1, dtok.Token(gone), 1)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, _, err = T.GetTechCardWithClothFormInput(ctx, gone.TechCardId, gone)
	require.ErrorIs(t, err, sql.ErrNoRows)

	// ── the shape is a cache: the card's lock_version never moved ──
	cardAfter, err := T.GetTechCardById(ctx, fx.cardID)
	require.NoError(t, err)
	require.Equal(t, cardBefore.LockVersion, cardAfter.LockVersion)

	// ── the cascade: a deleted fit model takes its shapes with it ──
	require.Equal(t, 1, rows(mslot))
	_, err = testDB.ExecContext(ctx, "DELETE FROM model WHERE id = ?", modelID)
	require.NoError(t, err)
	require.Equal(t, 0, rows(mslot))
	require.Equal(t, entity.ClothFormKeepVersions, rows(slot))

	// ── an ordinary save that writes the read's repair keeps the shape fresh (finding 5): the front
	// piece's interlining points at the label line — no sheet, no DXF block link, no operation names
	// that line — so the read only un-fuses the piece while its row still says fused. A shape saved
	// on that answer, then the card saved as read: the row now says what the answer said, and the
	// token must not move, or a save that changed nothing for the client makes its shape stale. ──
	var labelID int
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT id FROM tech_card_bom_item WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtLineLabel).Scan(&labelID))
	exec("UPDATE tech_card_piece SET fusing_bom_item_id = ? WHERE tech_card_id = ? AND line_key = ?", labelID, fx.cardID, rtPieceFront)()
	sheetsOf := func(tc *entity.TechCard) []string {
		var keys []string
		for _, p := range tc.Patterns {
			keys = append(keys, p.LineKey)
		}
		return keys
	}
	labelCard, labelIn := answer()
	require.False(t, frontOf(labelCard).Fused, "the answer drops the fusing that points at the label line")
	require.ElementsMatch(t, sheetsOf(cleanCard), sheetsOf(labelCard), "no sheet belongs to the label line")
	require.Len(t, labelCard.PieceDxfAliases, len(cleanCard.PieceDxfAliases), "nor any block link")
	onRead := labelIn.Token
	sl, err := save(slot, b1, onRead, 18)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, sl.State, "a shape computed on the repaired answer is fresh")
	var lock int
	require.NoError(t, testDB.QueryRowContext(ctx, "SELECT lock_version FROM tech_card WHERE id = ?", fx.cardID).Scan(&lock))
	require.NoError(t, T.UpdateTechCard(ctx, fx.cardID, &labelCard.TechCardInsert, lock), "the card saved as the read answered it")
	var frontFused bool
	require.NoError(t, testDB.QueryRowContext(ctx,
		"SELECT fused FROM tech_card_piece WHERE tech_card_id = ? AND line_key = ?", fx.cardID, rtPieceFront).Scan(&frontFused))
	require.False(t, frontFused, "the save wrote the repair")
	afterSave := tok(slot)
	require.Empty(t, digestOf(afterSave).Moved(digestOf(onRead)), "the save moved no part of the token")
	require.Equal(t, onRead, afterSave)
	require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State, "and the shape stays fresh")
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("ran out of time")
	}
}
