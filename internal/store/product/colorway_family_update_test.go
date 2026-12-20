package product

import (
	"database/sql"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// familyTestDictionary is the seeded dictionary's relevant slice (0130 hexes) plus UNK, which has
// no hex and can never be nearest.
func familyTestDictionary() []entity.Color {
	hex := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	return []entity.Color{
		{ID: 1, Code: "BLK", Name: "black", Hex: hex("#000000")},
		{ID: 2, Code: "WHT", Name: "white", Hex: hex("#FFFFFF")},
		{ID: 3, Code: "OFW", Name: "off-white", Hex: hex("#F5F5F0")},
		{ID: 4, Code: "NAV", Name: "navy", Hex: hex("#1A2238")},
		{ID: 5, Code: "BLU", Name: "blue", Hex: hex("#2A4B8D")},
		{ID: 99, Code: entity.ColorCodeUnknown, Name: "unknown"},
	}
}

// An update that names no family keeps the stored one unless the write CHANGES the main hex. The
// prod cases: «Classic White» #F5F5F0 filed by hand under WHT (nearest OFW) and «Dark blue» #2A3244
// under BLU (nearest NAV) must survive a save that re-sends their palette.
// MUTATION: drop the same-hex comparison — the re-sent cases move to OFW / NAV.
// MUTATION: treat a NULL stored hex as «same» — the UNK case stays UNK.
// MUTATION: drop the UNK case — «UNK + same hex re-sent» stays UNK.
func TestStoredFamilyOnUpdate(t *testing.T) {
	dict := familyTestDictionary()
	str := func(s string) *string { return &s }
	stored := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	palette := func(hex string) *entity.ColorwayDevelopmentPatch {
		return &entity.ColorwayDevelopmentPatch{Colours: []entity.ColorwayColour{{Label: "x", Hex: hex}}}
	}
	for _, tc := range []struct {
		name, family, storedHex string
		dev                     *entity.ColorwayDevelopmentPatch
		want                    string
	}{
		{"same palette hex re-sent keeps a hand-picked family", "WHT", "#F5F5F0", palette("#F5F5F0"), "WHT"},
		{"same hex, other case and padding", "BLU", "#2A3244", palette(" #2a3244 "), "BLU"},
		{"same dev_hex re-sent", "BLU", "#2A3244", &entity.ColorwayDevelopmentPatch{DevHex: str("#2A3244")}, "BLU"},
		{"changed palette hex: nearest to the new hex", "WHT", "#F5F5F0", palette("#1F2A44"), "NAV"},
		{"changed dev_hex: nearest to the new hex", "WHT", "#F5F5F0", &entity.ColorwayDevelopmentPatch{DevHex: str("#0B0B0B")}, "BLK"},
		{"no hex in the write", "WHT", "#F5F5F0", nil, "WHT"},
		{"a patch that states no hex", "WHT", "#F5F5F0", &entity.ColorwayDevelopmentPatch{Name: str("Classic White")}, "WHT"},
		{"UNK gets its first main hex", entity.ColorCodeUnknown, "", palette("#F5F5F0"), "OFW"},
		{"UNK, blank stored hex, first dev_hex", entity.ColorCodeUnknown, "  ", &entity.ColorwayDevelopmentPatch{DevHex: str("#1A2238")}, "NAV"},
		{"hex cleared: nothing to compare, stored stays", "WHT", "#F5F5F0", &entity.ColorwayDevelopmentPatch{DevHex: str("")}, "WHT"},
		{"malformed new hex: stored stays", "WHT", "#F5F5F0", palette("nope"), "WHT"},
		{"UNK + same hex re-sent: nearest (UNK is never hand-picked)", entity.ColorCodeUnknown, "#F5F5F0", palette("#F5F5F0"), "OFW"},
		{"UNK + same dev_hex re-sent, other case: nearest", entity.ColorCodeUnknown, "#1A2238", &entity.ColorwayDevelopmentPatch{DevHex: str(" #1a2238 ")}, "NAV"},
		{"UNK + a write that states no main hex: UNK", entity.ColorCodeUnknown, "#F5F5F0", &entity.ColorwayDevelopmentPatch{Name: str("x")}, entity.ColorCodeUnknown},
		{"UNK + no patch: UNK", entity.ColorCodeUnknown, "", nil, entity.ColorCodeUnknown},
		{"UNK + stated blank hex: UNK", entity.ColorCodeUnknown, "#F5F5F0", &entity.ColorwayDevelopmentPatch{DevHex: str("  ")}, entity.ColorCodeUnknown},
		{"UNK + blank palette hex: UNK", entity.ColorCodeUnknown, "", palette(""), entity.ColorCodeUnknown},
		{"UNK + malformed hex: UNK", entity.ColorCodeUnknown, "#F5F5F0", palette("nope"), entity.ColorCodeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := stored(tc.storedHex)
			if tc.storedHex == "  " {
				sh = sql.NullString{String: "  ", Valid: true}
			}
			if got := storedFamilyOnUpdate(tc.family, sh, tc.dev, dict); got != tc.want {
				t.Fatalf("family %s, want %s", got, tc.want)
			}
		})
	}

	// UNK with a hex but nothing to compare it with (every family archived or hex-less) stays UNK.
	t.Run("UNK + no comparable family: UNK", func(t *testing.T) {
		archived := sql.NullTime{Valid: true}
		none := []entity.Color{
			{ID: 1, Code: "BLK", Name: "black", Hex: sql.NullString{String: "#000000", Valid: true}, ArchivedAt: archived},
			{ID: 2, Code: "WHT", Name: "white"},
			{ID: 99, Code: entity.ColorCodeUnknown, Name: "unknown"},
		}
		if got := storedFamilyOnUpdate(entity.ColorCodeUnknown, sql.NullString{}, palette("#0B0B0B"), none); got != entity.ColorCodeUnknown {
			t.Fatalf("family %s, want %s", got, entity.ColorCodeUnknown)
		}
	})
}
