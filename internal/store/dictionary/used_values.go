package dictionary

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// Already-used values (dictionaries rework, S2).
//
// A group is a fixed list of free-text columns. Listing reads every exact stored spelling with how
// many places hold it, then folds and ranks in Go (entity.FoldUsedValues / entity.RankUsedValues):
// the key is Unicode NFC + case folding, which no MySQL collation reproduces, so SQL only groups by
// the exact bytes. Every branch casts to BINARY for two reasons — the columns do not share one
// collation (a UNION of them would be an illegal mix), and a _ci collation would fold «Black» and
// «black» into one group and hide the spelling the listing must return.
//
// Colourway group places, on live colourways — a colourway that is not archived itself
// (lifecycle_status <> 4) and whose style is not archived either (tech_card.approval_state
// obsolete). An archive is neither offered nor rewritten nor reported as skipped:
//   - the colourway's NAME PLACE, exactly one per colourway: product.dev_name when it is not blank,
//     else product.color (a row that only ever had the display name). A product.color whose row
//     has a non-blank dev_name is a projection of that name (storeutil.RefreshColorwayDisplayNames)
//     and is never listed, matched or counted — two places for one name would let a rename write
//     the projection the next save overwrites, or leave the storefront printing the old word.
//   - product_colour.label, the palette colours' words, each label one place.
//
// Material group: material.color of non-archived catalogue materials.
//
// Deliberately NOT in any group: product_colour_name_i18n.name (per-language names — another
// language's word is not a suggestion for this one), tech_card_colorway_usage.color (a recipe line's
// colour words, outside this lane's brief), tech_card_bom_item.color (a BOM line's own colour is part
// of the signed materials digest), and every frozen copy — order_item.color, release / tech-card
// snapshots, BOM material_snapshot, SKU tokens.

// colourwayFrom is the colourway with its style (LEFT JOIN — a colourway with no style row is live
// and mutable). p = product, tc = tech_card.
const colourwayFrom = `product p LEFT JOIN tech_card tc ON tc.id = p.style_id`

// colourwayLabelFrom is a palette colour with its colourway and style. pc = product_colour.
const colourwayLabelFrom = `product_colour pc JOIN product p ON p.id = pc.product_id
		LEFT JOIN tech_card tc ON tc.id = p.style_id`

// colourway live filter, shared by listing and rename.
const colourwayLive = `p.lifecycle_status <> 4 AND COALESCE(tc.approval_state, '') <> '` +
	string(entity.TechCardApprovalObsolete) + `'`

// colourwayMutable is colourwayLive minus released styles. A released style's colourways are frozen
// (storeutil.RequireMutableTechCard refuses every colourway write there), so a rename leaves them as
// they are and reports them as skipped.
const colourwayMutable = colourwayLive + ` AND COALESCE(tc.approval_state, '') <> '` +
	string(entity.TechCardApprovalReleased) + `'`

// colourwayFrozen is the live colourways of released styles — the Skipped places.
const colourwayFrozen = colourwayLive + ` AND tc.approval_state = '` + string(entity.TechCardApprovalReleased) + `'`

// The name place: dev_name when the colourway has its own name (the same test the display-name rule
// makes), else color.
const (
	colourwayHasOwnName = `NULLIF(TRIM(p.dev_name), '') IS NOT NULL`
	colourwayNoOwnName  = `NULLIF(TRIM(p.dev_name), '') IS NULL`
)

const colourwaySpellingsQuery = `
	SELECT CONVERT(v.b USING utf8mb4) AS value, COUNT(*) AS cnt, MIN(v.first_seen) AS first_seen
	FROM (
		SELECT CAST(p.dev_name AS BINARY) AS b, p.created_at AS first_seen
		FROM ` + colourwayFrom + ` WHERE ` + colourwayLive + ` AND ` + colourwayHasOwnName + `
		UNION ALL
		SELECT CAST(p.color AS BINARY), p.created_at
		FROM ` + colourwayFrom + ` WHERE ` + colourwayLive + ` AND ` + colourwayNoOwnName + ` AND TRIM(p.color) <> ''
		UNION ALL
		SELECT CAST(pc.label AS BINARY), p.created_at
		FROM ` + colourwayLabelFrom + `
		WHERE ` + colourwayLive + ` AND pc.label IS NOT NULL AND TRIM(pc.label) <> ''
	) v
	GROUP BY v.b`

const materialSpellingsQuery = `
	SELECT CONVERT(v.b USING utf8mb4) AS value, COUNT(*) AS cnt, MIN(v.first_seen) AS first_seen
	FROM (
		SELECT CAST(m.color AS BINARY) AS b, m.created_at AS first_seen
		FROM material m WHERE m.archived = FALSE AND m.color IS NOT NULL AND TRIM(m.color) <> ''
	) v
	GROUP BY v.b`

type usedValueSpellingRow struct {
	Value     string       `db:"value"`
	Count     int          `db:"cnt"`
	FirstSeen sql.NullTime `db:"first_seen"`
}

func loadUsedValueSpellings(ctx context.Context, db dependency.DB, group entity.UsedValueGroup) ([]entity.UsedValueSpelling, error) {
	var q string
	switch group {
	case entity.UsedValueGroupColorwayColour:
		q = colourwaySpellingsQuery
	case entity.UsedValueGroupMaterialColour:
		q = materialSpellingsQuery
	default:
		return nil, entity.ErrUsedValueGroupUnknown
	}
	rows, err := storeutil.QueryListNamed[usedValueSpellingRow](ctx, db, q, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("load used values of %s: %w", group, err)
	}
	out := make([]entity.UsedValueSpelling, 0, len(rows))
	for _, r := range rows {
		out = append(out, entity.UsedValueSpelling{Value: r.Value, Count: r.Count, First: r.FirstSeen.Time})
	}
	return out, nil
}

// ListUsedValues returns the group's used values folded by key and ranked against query.
func (s *Store) ListUsedValues(ctx context.Context, group entity.UsedValueGroup, query string, limit int) ([]entity.UsedValue, error) {
	spellings, err := loadUsedValueSpellings(ctx, s.DB, group)
	if err != nil {
		return nil, err
	}
	return entity.RankUsedValues(entity.FoldUsedValues(spellings), query, limit), nil
}

// matchingSpellings is every exact stored spelling whose key equals key(from).
func matchingSpellings(spellings []entity.UsedValueSpelling, from string) []string {
	key := entity.UsedValueKey(from)
	if key == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, sp := range spellings {
		if entity.UsedValueKey(sp.Value) == key {
			out = append(out, sp.Value)
		}
	}
	sort.Strings(out)
	return out
}

type countRow struct {
	N int `db:"n"`
}

// RenameUsedValue rewrites every stored spelling of key(from) to `to` across the group's columns in
// one transaction. `to` is normalised (entity.ValidateUsedValueTarget); places already holding
// exactly `to` are not rewritten and not counted. Frozen places are counted in Skipped.
//
// Audit: a colourway rename journals one tech_card_revision row per affected style (section
// colorways, action updated, author = actor) and bumps that style's lock_version so an open editor
// holding the old words gets a conflict instead of writing them back. The material catalogue has no
// journal — its rename is recorded only by the structured log line below.
func (s *Store) RenameUsedValue(ctx context.Context, group entity.UsedValueGroup, from, to, actor string) (entity.UsedValueRenameResult, error) {
	if !group.Valid() {
		return entity.UsedValueRenameResult{}, entity.ErrUsedValueGroupUnknown
	}
	to, err := entity.ValidateUsedValueTarget(to)
	if err != nil {
		return entity.UsedValueRenameResult{}, err
	}
	from = entity.NormalizeUsedValue(from) // as journalled and logged; matching goes by key anyway
	var res entity.UsedValueRenameResult
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		res = entity.UsedValueRenameResult{} // the tx may be retried
		db := rep.DB()
		spellings, err := loadUsedValueSpellings(ctx, db, group)
		if err != nil {
			return err
		}
		vals := matchingSpellings(spellings, from)
		if len(vals) == 0 {
			return nil
		}
		params := map[string]any{"vals": vals, "to": to}
		switch group {
		case entity.UsedValueGroupColorwayColour:
			res, err = renameColourwayColour(ctx, db, params, from, to, actor)
		case entity.UsedValueGroupMaterialColour:
			res, err = renameMaterialColour(ctx, db, params, actor)
		}
		return err
	})
	if err != nil {
		return entity.UsedValueRenameResult{}, err
	}
	slog.InfoContext(ctx, "used value renamed",
		slog.String("actor", actor),
		slog.String("group", string(group)),
		slog.String("from", from),
		slog.String("to", to),
		slog.Int("changed", res.Changed),
		slog.Int("skipped", res.Skipped),
	)
	return res, nil
}

// The colourway places, each kind as (FROM … WHERE match) so the counting and the updating
// statements below cannot drift apart. `cond` is the live/mutable/frozen filter. One row per place:
// (style_id, product_id) of the colourway holding it, and whether it is the colourway's name place.
//
// A place already spelled exactly `to` is not a rewritten place: it is neither matched nor counted
// nor touched (the `<> CAST(:to AS BINARY)` of every kind), so a rename to the word a place already
// holds is a no-op there.
func colourwayPlaces(cond string) string {
	return `
		SELECT p.style_id, p.id AS product_id, TRUE AS name_place FROM ` + colourwayFrom + `
		WHERE ` + cond + ` AND ` + colourwayOwnNameMatch + `
		UNION ALL
		SELECT p.style_id, p.id, TRUE FROM ` + colourwayFrom + `
		WHERE ` + cond + ` AND ` + colourwayDisplayOnlyMatch + `
		UNION ALL
		SELECT p.style_id, p.id, FALSE FROM ` + colourwayLabelFrom + `
		WHERE ` + cond + ` AND ` + colourwayLabelMatch
}

// The match of each place kind, against the spellings (:vals) and the target (:to).
const (
	// the name place is dev_name: the colourway has a name of its own
	colourwayOwnNameMatch = colourwayHasOwnName +
		` AND CAST(p.dev_name AS BINARY) IN (:vals) AND CAST(p.dev_name AS BINARY) <> CAST(:to AS BINARY)`
	// the name place is color: the colourway never had a name of its own, only the display name
	colourwayDisplayOnlyMatch = colourwayNoOwnName +
		` AND CAST(p.color AS BINARY) IN (:vals) AND CAST(p.color AS BINARY) <> CAST(:to AS BINARY)`
	colourwayLabelMatch = `CAST(pc.label AS BINARY) IN (:vals) AND CAST(pc.label AS BINARY) <> CAST(:to AS BINARY)`
)

type colourwayPlaceRow struct {
	StyleID   sql.NullInt32 `db:"style_id"`
	ProductID int           `db:"product_id"`
	NamePlace bool          `db:"name_place"`
}

func renameColourwayColour(ctx context.Context, db dependency.DB, params map[string]any, from, to, actor string) (entity.UsedValueRenameResult, error) {
	var res entity.UsedValueRenameResult
	frozen, err := storeutil.QueryNamedOne[countRow](ctx, db, `
		SELECT COUNT(*) AS n FROM (`+colourwayPlaces(colourwayFrozen)+`) x`, params)
	if err != nil {
		return res, fmt.Errorf("count frozen colourway places: %w", err)
	}
	res.Skipped = frozen.N

	// The places about to be rewritten, read before the updates under the same match shape.
	places, err := storeutil.QueryListNamed[colourwayPlaceRow](ctx, db, `
		SELECT x.style_id, x.product_id, x.name_place FROM (`+colourwayPlaces(colourwayMutable)+`) x`, params)
	if err != nil {
		return res, fmt.Errorf("list colourway places: %w", err)
	}
	want := len(places)
	if want == 0 {
		return res, nil
	}
	perStyle := map[int32]int{}
	styleIDs := make([]int, 0, 4)
	renamed := map[int]bool{}
	named := map[int]bool{}
	for _, r := range places {
		renamed[r.ProductID] = true
		if r.NamePlace {
			named[r.ProductID] = true
		}
		if r.StyleID.Valid {
			if _, seen := perStyle[r.StyleID.Int32]; !seen {
				styleIDs = append(styleIDs, int(r.StyleID.Int32))
			}
			perStyle[r.StyleID.Int32]++
		}
	}
	sort.Ints(styleIDs)

	updates := []struct{ kind, q string }{
		{"own name", `
			UPDATE ` + colourwayFrom + ` SET p.dev_name = :to
			WHERE ` + colourwayMutable + ` AND ` + colourwayOwnNameMatch},
		// A colourway with no name of its own (dev_name NULL / blank — the legacy code-only ones) has
		// product.color re-derived from the family's dictionary name on every colourway write.
		// Rewriting product.color there would be undone by the next save, so the new word becomes its
		// own name (dev_name), and the projection below prints it. Still one place.
		{"display-only name", `
			UPDATE ` + colourwayFrom + ` SET p.dev_name = :to
			WHERE ` + colourwayMutable + ` AND ` + colourwayDisplayOnlyMatch},
		{"palette label", `
			UPDATE ` + colourwayLabelFrom + ` SET pc.label = :to
			WHERE ` + colourwayMutable + ` AND ` + colourwayLabelMatch},
	}
	for _, u := range updates {
		n, err := storeutil.ExecNamedRows(ctx, db, u.q, params)
		if err != nil {
			return res, fmt.Errorf("rename colourway %s: %w", u.kind, err)
		}
		res.Changed += int(n)
	}
	if res.Changed != want {
		// The places were read under the same transaction; a mismatch means the statements drifted.
		// Only the name and label updates count: the projection refresh below is not a place.
		return res, fmt.Errorf("rename colourway colour: counted %d places, rewrote %d", want, res.Changed)
	}

	// product.color is never written by hand: the one display-name rule recomputes it for every
	// colourway whose name place was rewritten.
	if err := storeutil.RefreshColorwayDisplayNames(ctx, db, sortedIDs(named)); err != nil {
		return res, err
	}
	res.ColorwayIDs = sortedIDs(renamed)

	if len(styleIDs) == 0 {
		return res, nil
	}
	if err := storeutil.ExecNamed(ctx, db,
		`UPDATE tech_card SET lock_version = lock_version + 1 WHERE id IN (:ids)`,
		map[string]any{"ids": styleIDs}); err != nil {
		return res, fmt.Errorf("bump style lock versions: %w", err)
	}
	for _, id := range styleIDs {
		note := fmt.Sprintf("colour renamed «%s» → «%s» (%d places)", from, to, perStyle[int32(id)])
		if err := storeutil.ExecNamed(ctx, db, `
			INSERT INTO tech_card_revision (tech_card_id, author, section, action, change_note)
			VALUES (:tech_card_id, :author, 'colorways', 'updated', :note)`,
			map[string]any{
				"tech_card_id": id,
				"author":       sql.NullString{String: actor, Valid: actor != ""},
				"note":         note,
			}); err != nil {
			return res, fmt.Errorf("journal colour rename on style %d: %w", id, err)
		}
	}
	return res, nil
}

func sortedIDs(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

func renameMaterialColour(ctx context.Context, db dependency.DB, params map[string]any, actor string) (entity.UsedValueRenameResult, error) {
	var res entity.UsedValueRenameResult
	p := map[string]any{"vals": params["vals"], "to": params["to"], "actor": actor}
	n, err := storeutil.ExecNamedRows(ctx, db, `
		UPDATE material SET color = :to, lock_version = lock_version + 1, updated_by = :actor
		WHERE archived = FALSE AND CAST(color AS BINARY) IN (:vals) AND CAST(color AS BINARY) <> CAST(:to AS BINARY)`, p)
	if err != nil {
		return res, fmt.Errorf("rename material.color: %w", err)
	}
	res.Changed = int(n)
	return res, nil
}

// ColorwayFacesByID loads display name + main hex per colourway id (storeutil.ColorwayFacesByID).
func (s *Store) ColorwayFacesByID(ctx context.Context, ids []int) (map[int]entity.ColorwayFace, error) {
	return storeutil.ColorwayFacesByID(ctx, s.DB, ids)
}
