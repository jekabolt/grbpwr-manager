package storeutil

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// colorwayFaceSelect reads the three sources of entity.ColorwayMainHex in one pass. The rule itself
// stays in Go (entity.ColorwayMainHex) so every reader resolves the main colour the same way.
const colorwayFaceSelect = `
	SELECT p.id, COALESCE(p.color, '') AS display_name,
	       COALESCE(pc.hex, '') AS palette_hex, COALESCE(p.color_hex, '') AS override_hex,
	       COALESCE(dc.hex, '') AS dictionary_hex
	FROM product p
	LEFT JOIN product_colour pc ON pc.product_id = p.id AND pc.position = 0
	LEFT JOIN color dc ON dc.code = p.color_code`

type colorwayFaceRow struct {
	Id            int    `db:"id"`
	DisplayName   string `db:"display_name"`
	PaletteHex    string `db:"palette_hex"`
	OverrideHex   string `db:"override_hex"`
	DictionaryHex string `db:"dictionary_hex"`
}

func (r colorwayFaceRow) face() entity.ColorwayFace {
	return entity.ColorwayFace{
		DisplayName: r.DisplayName,
		MainHex:     entity.ColorwayMainHex(r.PaletteHex, r.OverrideHex, r.DictionaryHex),
	}
}

// ColorwayFacesByID loads the display name and main hex of the given colourways (product ids).
// Unknown ids are absent from the map; ids <= 0 are ignored.
func ColorwayFacesByID(ctx context.Context, db dependency.DB, ids []int) (map[int]entity.ColorwayFace, error) {
	want := make([]int, 0, len(ids))
	seen := make(map[int]bool, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	out := make(map[int]entity.ColorwayFace, len(want))
	if len(want) == 0 {
		return out, nil
	}
	rows, err := QueryListNamed[colorwayFaceRow](ctx, db, colorwayFaceSelect+`
	WHERE p.id IN (:ids)`, map[string]any{"ids": want})
	if err != nil {
		return nil, fmt.Errorf("load colourway faces: %w", err)
	}
	for _, r := range rows {
		out[r.Id] = r.face()
	}
	return out, nil
}
