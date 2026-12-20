package entity

import (
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// UsedValueGroup names one family of free-text columns whose already-typed values are offered back
// as suggestions and can be renamed together. The set is meant to grow (collections, tags, print
// colours, suppliers); each group lists its columns in the store.
type UsedValueGroup string

const (
	// UsedValueGroupColorwayColour is the colourway's colour words: its one name (product.dev_name,
	// or product.color on a row that never had a name of its own — elsewhere product.color is the
	// name's projection, not a place) and product_colour.label.
	UsedValueGroupColorwayColour UsedValueGroup = "colorway_colour"
	// UsedValueGroupMaterialColour is the material catalogue's colour: material.color.
	UsedValueGroupMaterialColour UsedValueGroup = "material_colour"
)

// Valid reports a known group.
func (g UsedValueGroup) Valid() bool {
	switch g {
	case UsedValueGroupColorwayColour, UsedValueGroupMaterialColour:
		return true
	}
	return false
}

const (
	// UsedValuesDefaultLimit is the page size when the caller asks for none.
	UsedValuesDefaultLimit = 20
	// UsedValuesMaxLimit caps one answer.
	UsedValuesMaxLimit = 50
	// UsedValueMaxRunes is the narrowest column a rename may write into (product_colour.label and
	// material.color are VARCHAR(64)), so a new spelling longer than that is refused up front rather
	// than half-written.
	UsedValueMaxRunes = 64
)

var (
	// ErrUsedValueGroupUnknown is returned for a group the server does not list.
	ErrUsedValueGroupUnknown = errors.New("unknown used-value group")
	// ErrUsedValueEmpty is returned when a rename target is empty after normalisation.
	ErrUsedValueEmpty = errors.New("new value is empty")
	// ErrUsedValueTooLong is returned when a rename target exceeds UsedValueMaxRunes.
	ErrUsedValueTooLong = errors.New("new value is too long")
)

// UsedValueSpelling is one exact stored spelling and how many places hold it.
type UsedValueSpelling struct {
	Value string    `db:"value"`
	Count int       `db:"cnt"`
	First time.Time `db:"first_seen"`
}

// UsedValue is one suggestion: every spelling sharing a key, folded into one row.
type UsedValue struct {
	// Value is the most frequent spelling under Key (ties go to the earliest stored one).
	Value string
	// Count is the number of places holding any spelling of Key.
	Count int
	// Key is UsedValueKey of every spelling folded here.
	Key string
}

// NormalizeUsedValue is the spelling a rename writes: Unicode NFC, trimmed, inner whitespace runs
// collapsed to one space. Case is kept — it is the user's choice.
func NormalizeUsedValue(s string) string {
	return strings.Join(strings.FieldsFunc(norm.NFC.String(s), unicode.IsSpace), " ")
}

// UsedValueKey is the normalisation key two spellings must share to count as the same value:
// NormalizeUsedValue plus case folding. Nothing fuzzier — «Black 6 C» and «Black» are different
// values, and so are «Blak» and «Black» (the near-spelling tier of the listing only ranks them).
func UsedValueKey(s string) string {
	return norm.NFC.String(cases.Fold().String(NormalizeUsedValue(s)))
}

// ValidateUsedValueTarget normalises a rename target and refuses what no column can hold.
func ValidateUsedValueTarget(to string) (string, error) {
	v := NormalizeUsedValue(to)
	if v == "" {
		return "", ErrUsedValueEmpty
	}
	if utf8.RuneCountInString(v) > UsedValueMaxRunes {
		return "", ErrUsedValueTooLong
	}
	return v, nil
}

// FoldUsedValues groups exact spellings by key. Value is the most frequent spelling; a tie goes to
// the spelling stored first, then to the byte-smaller one so the answer never flips between calls.
// Empty and whitespace-only spellings are dropped. The result is ordered by count desc, key asc.
func FoldUsedValues(spellings []UsedValueSpelling) []UsedValue {
	type acc struct {
		out   UsedValue
		best  UsedValueSpelling
		first bool
	}
	byKey := make(map[string]*acc, len(spellings))
	order := make([]string, 0, len(spellings))
	for _, sp := range spellings {
		if sp.Count <= 0 {
			continue
		}
		key := UsedValueKey(sp.Value)
		if key == "" {
			continue
		}
		a, ok := byKey[key]
		if !ok {
			a = &acc{out: UsedValue{Key: key}}
			byKey[key] = a
			order = append(order, key)
		}
		a.out.Count += sp.Count
		if !a.first || spellingBeats(sp, a.best) {
			a.best = sp
			a.first = true
		}
	}
	out := make([]UsedValue, 0, len(order))
	for _, k := range order {
		a := byKey[k]
		a.out.Value = a.best.Value
		out = append(out, a.out)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func spellingBeats(a, b UsedValueSpelling) bool {
	if a.Count != b.Count {
		return a.Count > b.Count
	}
	if !a.First.Equal(b.First) {
		return a.First.Before(b.First)
	}
	return a.Value < b.Value
}

// ClampUsedValuesLimit applies the default and the cap.
func ClampUsedValuesLimit(limit int) int {
	if limit <= 0 {
		return UsedValuesDefaultLimit
	}
	if limit > UsedValuesMaxLimit {
		return UsedValuesMaxLimit
	}
	return limit
}

// usedValueTier is a row's place in a query answer; lower is better.
type usedValueTier int

const (
	tierExact usedValueTier = iota
	tierPrefix
	tierNear
	tierNone
)

// UsedValueNearDistance is the largest edit distance the near-spelling tier admits for a query key
// of the given length in letters: 1 up to five letters, 2 beyond.
func UsedValueNearDistance(queryKeyRunes int) int {
	if queryKeyRunes <= 5 {
		return 1
	}
	return 2
}

// RankUsedValues orders folded values for one answer and cuts it to limit (clamped).
//
// Without a query (empty after normalisation): by count desc. With one: rows whose key equals the
// query key, then rows whose key — or any word of it — starts with the query key, then near
// spellings (edit distance within UsedValueNearDistance), and nothing else. Inside a tier: count
// desc, key asc; the near tier puts the smaller distance first.
func RankUsedValues(values []UsedValue, query string, limit int) []UsedValue {
	limit = ClampUsedValuesLimit(limit)
	q := UsedValueKey(query)
	type ranked struct {
		v    UsedValue
		tier usedValueTier
		dist int
	}
	rows := make([]ranked, 0, len(values))
	if q == "" {
		for _, v := range values {
			rows = append(rows, ranked{v: v})
		}
	} else {
		qr := []rune(q)
		maxDist := UsedValueNearDistance(len(qr))
		for _, v := range values {
			tier, dist := rankUsedValue(v.Key, q, qr, maxDist)
			if tier == tierNone {
				continue
			}
			rows = append(rows, ranked{v: v, tier: tier, dist: dist})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.dist != b.dist {
			return a.dist < b.dist
		}
		if a.v.Count != b.v.Count {
			return a.v.Count > b.v.Count
		}
		return a.v.Key < b.v.Key
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]UsedValue, len(rows))
	for i := range rows {
		out[i] = rows[i].v
	}
	return out
}

func rankUsedValue(key, q string, qr []rune, maxDist int) (usedValueTier, int) {
	if key == q {
		return tierExact, 0
	}
	if strings.HasPrefix(key, q) {
		return tierPrefix, 0
	}
	for _, w := range strings.Split(key, " ") {
		if strings.HasPrefix(w, q) {
			return tierPrefix, 0
		}
	}
	if d, ok := runeEditDistanceAtMost([]rune(key), qr, maxDist); ok {
		return tierNear, d
	}
	return tierNone, 0
}

// runeEditDistanceAtMost is the Levenshtein distance between a and b when it is at most max.
func runeEditDistanceAtMost(a, b []rune, max int) (int, bool) {
	if d := len(a) - len(b); d > max || -d > max {
		return 0, false
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			rowMin = min(rowMin, cur[j])
		}
		if rowMin > max {
			return 0, false
		}
		prev, cur = cur, prev
	}
	if prev[len(b)] > max {
		return 0, false
	}
	return prev[len(b)], true
}

// UsedValueRenameResult is what a rename did.
type UsedValueRenameResult struct {
	// Changed is the number of places (column cells) rewritten.
	Changed int
	// Skipped is the number of places that hold a matching spelling but are frozen (a released
	// style's colourway) and were left as they are.
	Skipped int
	// ColorwayIDs are the colourways (product ids) with at least one rewritten place, distinct and
	// ascending — the storefront pages to redraw. Always empty for the material group.
	ColorwayIDs []int
}

// ColorwayFace is a colourway's read-only face for messages that only carry its code: the display
// name (product.color) and the main hex (ColorwayMainHex).
type ColorwayFace struct {
	DisplayName string
	MainHex     string
}

// ColorwayMainHex is the colourway's main colour on screen, one rule for every reader: the palette
// main colour (product_colour position 0) when it has a hex, else the colourway's own color_hex
// override, else the dictionary colour's hex, else empty. Values are trimmed; an empty one passes
// to the next source.
func ColorwayMainHex(paletteMainHex, colorHexOverride, dictionaryHex string) string {
	for _, h := range []string{paletteMainHex, colorHexOverride, dictionaryHex} {
		if h = strings.TrimSpace(h); h != "" {
			return h
		}
	}
	return ""
}
