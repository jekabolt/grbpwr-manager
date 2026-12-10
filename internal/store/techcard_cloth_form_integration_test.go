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
// server digest over the real tables, save → fresh, a sheet edit → stale with the reason, a save on
// an old token accepted as stale, the fresh row preferred over a newer stale one, the per-slot cap
// that never drops today's row, a structure edit → none and the old token refused, the undo making
// the old rows current again, the fit-model slot apart from the default mannequin, and the cascade.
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

	slot := entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: fx.sizeA}
	b1 := entity.ClothFormBuild{SolverVersion: "rt-solver-1", Mesher: "m1", FabricByPanel: map[string]string{"BP": "melton"}}
	read := func(s entity.ClothFormSlot, b entity.ClothFormBuild) entity.ClothFormResult {
		t.Helper()
		res, err := T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: s, Build: b})
		require.NoError(t, err)
		return res
	}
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

	// ── nothing stored: none, with today's token for the client to compute on ──
	r0 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateNone, r0.State)
	require.Nil(t, r0.Form)
	tokSlot, tok0, err := entity.ParseClothFormToken(r0.CurrentToken)
	require.NoError(t, err)
	require.Equal(t, slot, tokSlot)
	require.Equal(t, r0.CurrentToken, read(slot, b1).CurrentToken, "the digest is stable across reads")

	// ── save on today's token → fresh; the bytes come back byte for byte ──
	s1, err := save(slot, b1, r0.CurrentToken, 0.25)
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
	_, tok1, err := entity.ParseClothFormToken(r2.CurrentToken)
	require.NoError(t, err)
	require.Equal(t, tok0.Structure, tok1.Structure, "a sheet edit does not move the structure")

	// A save computed on the old token is accepted and marked stale, not thrown away.
	s2, err := save(slot, b1, r0.CurrentToken, 0.5)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateStale, s2.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartPattern}, s2.StaleReasons)
	require.Equal(t, r2.CurrentToken, s2.CurrentToken)
	require.Equal(t, 1, rows(slot), "the same input twice is one row, the newer bytes win")
	require.Equal(t, cfRTPayload(0.5).Positions, read(slot, b1).Form.Form.Positions)

	// ── the same input again: the better-settled shape stays ──
	// The step limit after a rest, and a rest with a larger residual move, are both kept out.
	limit := entity.ClothFormSettle{Reason: entity.ClothFormSettleStepLimit, ThresholdMm: 0.5, WindowSteps: 12, Steps: 480, ResidualMm: 0.1}
	for _, st := range []entity.ClothFormSettle{limit, cfRTRest(0.5, 0.35)} {
		k, err := saveSettled(slot, b1, r0.CurrentToken, 0.6, st)
		require.NoError(t, err)
		require.True(t, k.KeptExisting, "%+v must not replace rest(0.5, 0.3)", st)
		require.Equal(t, cfRTRest(0.5, 0.3), k.Form.Form.Settle, "the answer describes the kept shape")
		require.Equal(t, s2.Form.SavedAt, k.Form.SavedAt, "the kept row is untouched")
		got := read(slot, b1).Form.Form
		require.Equal(t, cfRTPayload(0.5).Positions, got.Positions)
		require.Equal(t, cfRTRest(0.5, 0.3), got.Settle)
	}
	// A rest on a stricter threshold replaces it.
	k, err := saveSettled(slot, b1, r0.CurrentToken, 0.7, cfRTRest(0.25, 0.2))
	require.NoError(t, err)
	require.False(t, k.KeptExisting)
	require.Equal(t, cfRTRest(0.25, 0.2), k.Form.Form.Settle)
	got := read(slot, b1).Form.Form
	require.Equal(t, cfRTPayload(0.7).Positions, got.Positions)
	require.Equal(t, cfRTRest(0.25, 0.2), got.Settle)
	require.Equal(t, 1, rows(slot))

	// Recomputed on today's token → fresh; then a late save from another tab on the old token is
	// newer but stale, and the read still prefers the fresh one.
	s3, err := save(slot, b1, r2.CurrentToken, 0.75)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, s3.State)
	late, err := saveSettled(slot, b1, r0.CurrentToken, 0.8, cfRTRest(0.1, 0.05)) // better settled: it replaces, so it is newer
	require.NoError(t, err)
	require.False(t, late.KeptExisting)
	r3 := read(slot, b1)
	require.Equal(t, entity.ClothFormStateFresh, r3.State)
	require.Equal(t, cfRTPayload(0.75).Positions, r3.Form.Form.Positions)

	// ── the cap: three per slot, and today's row is never the one dropped ──
	tokens := []string{r0.CurrentToken, r2.CurrentToken}
	for range 3 {
		bumpSheet()
		tokens = append(tokens, read(slot, b1).CurrentToken)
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
	require.Equal(t, today, rc.FormToken)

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
	require.Equal(t, today, ru.CurrentToken)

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
	_, mtok, err := entity.ParseClothFormToken(rm.CurrentToken)
	require.NoError(t, err)
	_, dtok, err := entity.ParseClothFormToken(ru.CurrentToken)
	require.NoError(t, err)
	require.NotEqual(t, dtok.Mannequin, mtok.Mannequin)
	require.Equal(t, dtok.Pattern, mtok.Pattern)
	_, err = save(mslot, b1, rm.CurrentToken, 3)
	require.NoError(t, err)
	require.Equal(t, entity.ClothFormStateFresh, read(mslot, b1).State)
	_, err = testDB.ExecContext(ctx, "UPDATE model_measurement SET measurement_value_mm = 900 WHERE model_id = ?", modelID)
	require.NoError(t, err)
	rm2 := read(mslot, b1)
	require.Equal(t, entity.ClothFormStateStale, rm2.State)
	require.Equal(t, []entity.ClothFormPart{entity.ClothFormPartMannequin}, rm2.StaleReasons)
	require.Equal(t, entity.ClothFormStateFresh, read(slot, b1).State, "a model edit does not touch the default mannequin")

	// ── refusals: the field is named; a missing card is NotFound ──
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: 999999}, Build: b1})
	require.Equal(t, "size_not_found", cfRTReason(t, err))
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: fx.cardID, SizeId: fx.sizeA, ModelId: 999999}, Build: b1})
	require.Equal(t, "model_not_found", cfRTReason(t, err))
	_, err = T.GetTechCardClothForm(ctx, entity.ClothFormRead{Slot: entity.ClothFormSlot{TechCardId: 999999999, SizeId: fx.sizeA}, Build: b1})
	require.ErrorIs(t, err, sql.ErrNoRows)
	gone := entity.ClothFormSlot{TechCardId: 999999999, SizeId: fx.sizeA}
	_, err = save(gone, b1, dtok.Token(gone), 1)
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
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("ran out of time")
	}
}
