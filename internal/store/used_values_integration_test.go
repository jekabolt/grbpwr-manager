package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// Already-used values (dictionaries rework S2): ListUsedValues counts every place of a group across
// its columns, RenameUsedValue rewrites them in one transaction, skips frozen (released) styles and
// leaves archived rows — an archived colourway, or any colourway of an archived (obsolete) style —
// alone. A colourway has ONE name place: dev_name, or color on a row with no name of its own;
// otherwise product.color is the name's projection and never a place. The words are made up so
// seed data never matches them.

func usedValuesStore(ctx context.Context, t *testing.T) *MYSQLStore {
	t.Helper()
	cfg := *testCfg
	cfg.Automigrate = true
	s, err := NewForTest(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func usedValuesColourway(ctx context.Context, t *testing.T, styleID int, code, color string, devName sql.NullString, status int) int {
	t.Helper()
	id := tcicColourway(ctx, t, styleID, code)
	_, err := testDB.ExecContext(ctx, `UPDATE product SET color = ?, dev_name = ?, lifecycle_status = ? WHERE id = ?`,
		color, devName, status, id)
	require.NoError(t, err)
	return id
}

type usedValuesProductRow struct {
	Color   string
	DevName sql.NullString
}

func usedValuesReadProduct(ctx context.Context, t *testing.T, id int) usedValuesProductRow {
	t.Helper()
	var r usedValuesProductRow
	require.NoError(t, testDB.QueryRowContext(ctx, `SELECT color, dev_name FROM product WHERE id = ?`, id).Scan(&r.Color, &r.DevName))
	return r
}

func usedValuesLockVersion(ctx context.Context, t *testing.T, styleID int) int {
	t.Helper()
	var v int
	require.NoError(t, testDB.QueryRowContext(ctx, `SELECT lock_version FROM tech_card WHERE id = ?`, styleID).Scan(&v))
	return v
}

func usedValuesRevisions(ctx context.Context, t *testing.T, styleID int) []string {
	t.Helper()
	rows, err := testDB.QueryContext(ctx, `SELECT CONCAT(COALESCE(author, ''), '|', section, '|', action, '|', COALESCE(change_note, ''))
		FROM tech_card_revision WHERE tech_card_id = ? AND section = 'colorways' ORDER BY id`, styleID)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestUsedValuesColourwayListAndRename(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s := usedValuesStore(ctx, t)
	D := s.Dictionary()
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }

	live := insertSeasonedTestStyle(ctx, t, "UVLIVE", "SS", "SS26", 2026)
	released := insertSeasonedTestStyle(ctx, t, "UVREL", "SS", "SS26", 2026)
	_, err := testDB.ExecContext(ctx, `UPDATE tech_card SET approval_state = 'released' WHERE id = ?`, released)
	require.NoError(t, err)
	obsolete := insertSeasonedTestStyle(ctx, t, "UVOBS", "SS", "SS26", 2026)
	_, err = testDB.ExecContext(ctx, `UPDATE tech_card SET approval_state = 'obsolete' WHERE id = ?`, obsolete)
	require.NoError(t, err)

	legacy := usedValuesColourway(ctx, t, live, "BLK", "Zorblue", sql.NullString{}, 1) // no name of its own
	named := usedValuesColourway(ctx, t, live, "WHT", "ZORBLUE", ns("Zorblue"), 1)
	_, err = testDB.ExecContext(ctx, `INSERT INTO product_colour (product_id, position, label, hex) VALUES (?, 0, 'zorBlue', '#112233')`, named)
	require.NoError(t, err)
	frozen := usedValuesColourway(ctx, t, released, "BLK", "Zorblue", sql.NullString{}, 1)
	archived := usedValuesColourway(ctx, t, live, "GRY", "Zorblue", sql.NullString{}, 4)
	// Not archived itself, but its style is: an archive all the same.
	ofObsolete := usedValuesColourway(ctx, t, obsolete, "BLK", "Zorblue", sql.NullString{}, 1)
	other := usedValuesColourway(ctx, t, live, "OFW", "Zorbleu", sql.NullString{}, 1) // near spelling, another key

	got, err := D.ListUsedValues(ctx, entity.UsedValueGroupColorwayColour, "zorb", 20)
	require.NoError(t, err)
	require.Len(t, got, 2)
	// legacy.color + named.dev_name + named label + frozen.color. Not named.color «ZORBLUE» (the
	// projection of its own name), not the archived colourway, not the obsolete style's one.
	require.Equal(t, entity.UsedValue{Value: "Zorblue", Count: 4, Key: "zorblue"}, got[0])
	require.Equal(t, entity.UsedValue{Value: "Zorbleu", Count: 1, Key: "zorbleu"}, got[1])

	lockBefore := usedValuesLockVersion(ctx, t, live)
	frozenLockBefore := usedValuesLockVersion(ctx, t, released)
	obsoleteLockBefore := usedValuesLockVersion(ctx, t, obsolete)

	res, err := D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, " ZORBLUE ", "  Midnight   Zor ", "uv-tester")
	require.NoError(t, err)
	// The storefront redraws the rewritten colourways only: not the released style's, not the archived
	// one, not the obsolete style's. Three places: legacy's name (color), named's name (dev_name), its label.
	wantIDs := []int{legacy, named}
	if wantIDs[0] > wantIDs[1] {
		wantIDs[0], wantIDs[1] = wantIDs[1], wantIDs[0]
	}
	require.Equal(t, entity.UsedValueRenameResult{Changed: 3, Skipped: 1, ColorwayIDs: wantIDs}, res)
	require.NotContains(t, res.ColorwayIDs, frozen)
	require.NotContains(t, res.ColorwayIDs, archived)
	require.NotContains(t, res.ColorwayIDs, ofObsolete)

	// The legacy colourway gets the word as its own name, so the next colourway write's display-name
	// refresh keeps it (TestUsedValuesRenameSticksOnLegacyColourway); product.color of both is the
	// display-name rule's projection of the new name, not a hand-written copy.
	require.Equal(t, usedValuesProductRow{Color: "Midnight Zor", DevName: ns("Midnight Zor")}, usedValuesReadProduct(ctx, t, legacy))
	require.Equal(t, usedValuesProductRow{Color: "Midnight Zor", DevName: ns("Midnight Zor")}, usedValuesReadProduct(ctx, t, named))
	var label string
	require.NoError(t, testDB.QueryRowContext(ctx, `SELECT label FROM product_colour WHERE product_id = ? AND position = 0`, named).Scan(&label))
	require.Equal(t, "Midnight Zor", label)
	require.Equal(t, usedValuesProductRow{Color: "Zorblue"}, usedValuesReadProduct(ctx, t, frozen), "a released style is frozen")
	require.Equal(t, usedValuesProductRow{Color: "Zorblue"}, usedValuesReadProduct(ctx, t, archived), "an archived colourway is an archive")
	require.Equal(t, usedValuesProductRow{Color: "Zorblue"}, usedValuesReadProduct(ctx, t, ofObsolete), "an obsolete style's colourway is an archive")
	require.Equal(t, usedValuesProductRow{Color: "Zorbleu"}, usedValuesReadProduct(ctx, t, other), "a near spelling is another value")

	require.Equal(t, lockBefore+1, usedValuesLockVersion(ctx, t, live), "an open editor of the style must conflict")
	require.Equal(t, frozenLockBefore, usedValuesLockVersion(ctx, t, released))
	require.Equal(t, []string{"uv-tester|colorways|updated|colour renamed «ZORBLUE» → «Midnight Zor» (3 places)"},
		usedValuesRevisions(ctx, t, live))
	require.Empty(t, usedValuesRevisions(ctx, t, released))
	require.Equal(t, obsoleteLockBefore, usedValuesLockVersion(ctx, t, obsolete), "an archived style's lock is not touched")
	require.Empty(t, usedValuesRevisions(ctx, t, obsolete), "an archived style's journal is not touched")

	got, err = D.ListUsedValues(ctx, entity.UsedValueGroupColorwayColour, "midnight zor", 20)
	require.NoError(t, err)
	require.Equal(t, entity.UsedValue{Value: "Midnight Zor", Count: 3, Key: "midnight zor"}, got[0])

	// Again: only the frozen place still holds the old word — nothing to change, still reported.
	res, err = D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "zorblue", "Midnight Zor", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, entity.UsedValueRenameResult{Changed: 0, Skipped: 1}, res)
	require.Equal(t, lockBefore+1, usedValuesLockVersion(ctx, t, live), "a no-op rename bumps nothing")

	// No spelling of that key anywhere: zero, no error.
	res, err = D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "nothing-like-it", "x", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, entity.UsedValueRenameResult{}, res)

	_, err = D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "zorbleu", "   ", "uv-tester")
	require.ErrorIs(t, err, entity.ErrUsedValueEmpty)
	require.Equal(t, usedValuesProductRow{Color: "Zorbleu"}, usedValuesReadProduct(ctx, t, other))
}

// A colourway whose stored display name diverges from its own name (older rows: color = the
// family's name, dev_name = the colourway's own word) has ONE name place, dev_name. product.color
// there is a projection: not offered, not matched by a rename of its word, and recomputed by the
// display-name rule when the name is renamed. Made-up words stand in for «Black» / «Midnight» so no
// seed colourway is touched.
func TestUsedValuesDivergentColourwayHasOneName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s := usedValuesStore(ctx, t)
	D := s.Dictionary()
	ns := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }

	style := insertSeasonedTestStyle(ctx, t, "UVDIV", "SS", "SS26", 2026)
	divergent := usedValuesColourway(ctx, t, style, "BLK", "Zorblack", ns("Zormidnight"), 1)
	// A row that only ever had the display name: its color IS its name place.
	plain := usedValuesColourway(ctx, t, style, "WHT", "Zorblack", sql.NullString{}, 1)

	got, err := D.ListUsedValues(ctx, entity.UsedValueGroupColorwayColour, "zorblack", 20)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, entity.UsedValue{Value: "Zorblack", Count: 1, Key: "zorblack"}, got[0], "the divergent row's projection is not offered")

	res, err := D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "Zorblack", "Zorjet Black", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, entity.UsedValueRenameResult{Changed: 1, ColorwayIDs: []int{plain}}, res)
	require.Equal(t, usedValuesProductRow{Color: "Zorblack", DevName: ns("Zormidnight")}, usedValuesReadProduct(ctx, t, divergent),
		"renaming the projection's word does not touch the row")
	require.Equal(t, usedValuesProductRow{Color: "Zorjet Black", DevName: ns("Zorjet Black")}, usedValuesReadProduct(ctx, t, plain))

	res, err = D.RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "zormidnight", "Zornightfall", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, entity.UsedValueRenameResult{Changed: 1, ColorwayIDs: []int{divergent}}, res)
	require.Equal(t, usedValuesProductRow{Color: "Zornightfall", DevName: ns("Zornightfall")}, usedValuesReadProduct(ctx, t, divergent),
		"the storefront prints the renamed name")
}

// A legacy colourway (no name of its own, product.color = the dictionary family's name) renamed and
// then saved again keeps the new word: the rename gave it the word as its own name, and the
// display-name refresh every colourway write runs reads the colourway's own name first.
func TestUsedValuesRenameSticksOnLegacyColourway(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s := usedValuesStore(ctx, t)
	mediaID, langID, prices := commonWriteTestFixtures(ctx, t, s)

	styleID := insertSeasonedTestStyle(ctx, t, "UVLEG", "SS", "SS26", 2026)
	id, err := s.Products().CreateColorway(ctx, styleID, newColorwayInsert("GRY", "grey", "UVLEG", mediaID, langID, prices),
		[]int{mediaID}, nil, prices, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), "DELETE FROM product WHERE id = ?", id) })
	before := usedValuesReadProduct(ctx, t, id)
	require.False(t, before.DevName.Valid && before.DevName.String != "", "a legacy colourway has no name of its own")
	require.Equal(t, "grey", before.Color, "product.color is the dictionary family's name")

	res, err := s.Dictionary().RenameUsedValue(ctx, entity.UsedValueGroupColorwayColour, "Grey", "Zorslate", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, 1, res.Changed)

	comment := "uv touch"
	_, err = s.Products().UpdateColorway(ctx, id, usedValuesLockVersion(ctx, t, styleID), nil, nil, nil, nil,
		&entity.ColorwayDevelopmentPatch{Comment: &comment})
	require.NoError(t, err)
	require.Equal(t, "Zorslate", usedValuesReadProduct(ctx, t, id).Color, "the next colourway write keeps the renamed word")
}

func TestUsedValuesMaterialListAndRename(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s := usedValuesStore(ctx, t)
	D := s.Dictionary()

	insert := func(name, color string, archived bool) int {
		res, err := testDB.ExecContext(ctx, `INSERT INTO material (name, section, unit, color, archived) VALUES (?, 'fabric', 'm', ?, ?)`,
			name, color, archived)
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), "DELETE FROM material WHERE id = ?", id) })
		return int(id)
	}
	a := insert("UV mat a", "Zorgreen", false)
	b := insert("UV mat b", "zorgreen", false)
	c := insert("UV mat c", "Zorgreen", false)
	gone := insert("UV mat d", "ZORGREEN", true)

	got, err := D.ListUsedValues(ctx, entity.UsedValueGroupMaterialColour, "", 50)
	require.NoError(t, err)
	var found *entity.UsedValue
	for i := range got {
		if got[i].Key == "zorgreen" {
			found = &got[i]
		}
	}
	require.NotNil(t, found)
	require.Equal(t, entity.UsedValue{Value: "Zorgreen", Count: 3, Key: "zorgreen"}, *found)

	read := func(id int) (string, int, sql.NullString) {
		var color string
		var lock int
		var by sql.NullString
		require.NoError(t, testDB.QueryRowContext(ctx, `SELECT color, lock_version, updated_by FROM material WHERE id = ?`, id).Scan(&color, &lock, &by))
		return color, lock, by
	}
	_, lockA, _ := read(a)
	_, lockB, _ := read(b)
	_, lockC, _ := read(c)

	res, err := D.RenameUsedValue(ctx, entity.UsedValueGroupMaterialColour, "ZorGreen", "Zorgreen", "uv-tester")
	require.NoError(t, err)
	require.Equal(t, entity.UsedValueRenameResult{Changed: 1}, res, "only the one spelling that differs is rewritten")
	require.Empty(t, res.ColorwayIDs, "a material rename redraws no colourway")
	color, lock, by := read(b)
	require.Equal(t, "Zorgreen", color)
	require.Equal(t, sql.NullString{String: "uv-tester", Valid: true}, by)
	require.Equal(t, lockB+1, lock, "an open material form must conflict")
	_, gotLockA, _ := read(a)
	require.Equal(t, lockA, gotLockA, "a place already holding the word is not touched")
	_, gotLockC, _ := read(c)
	require.Equal(t, lockC, gotLockC)
	color, _, _ = read(gone)
	require.Equal(t, "ZORGREEN", color, "an archived material is not rewritten")
}
