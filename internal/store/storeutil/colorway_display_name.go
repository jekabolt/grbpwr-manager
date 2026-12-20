package storeutil

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
)

// The display-name rule of a colourway, the one SQL text every writer runs. product.color is what
// every legacy reader prints (orders, lays, the run pack, the storefront cart) and is never written
// by hand: it is the colourway's own name (dev_name) whenever that is not blank, the family's
// dictionary name only when it is — the rule dto.ResolveColorwayFamily follows too. updated_at
// moves with it on purpose, the display name did change.
const refreshColorwayDisplayNameUpdate = `
		UPDATE product p
		JOIN color c ON c.code = p.color_code
		SET p.color = CASE
			WHEN NULLIF(TRIM(p.dev_name), '') IS NOT NULL
			THEN TRIM(p.dev_name)
			ELSE c.name
		END`

const (
	// RefreshColorwayDisplayNameQuery recomputes product.color of one colourway (param id).
	RefreshColorwayDisplayNameQuery = refreshColorwayDisplayNameUpdate + `
		WHERE p.id = :id`
	// RefreshColorwayDisplayNamesQuery is the same rule for several colourways (param ids).
	RefreshColorwayDisplayNamesQuery = refreshColorwayDisplayNameUpdate + `
		WHERE p.id IN (:ids)`
)

// RefreshColorwayDisplayNames recomputes product.color of the given colourways by the one
// display-name rule. No ids, no statement.
func RefreshColorwayDisplayNames(ctx context.Context, db dependency.DB, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	if err := ExecNamed(ctx, db, RefreshColorwayDisplayNamesQuery, map[string]any{"ids": ids}); err != nil {
		return fmt.Errorf("refresh display names of %d colourways: %w", len(ids), err)
	}
	return nil
}
