package entity

import (
	"strings"
	"testing"
	"time"
)

func TestUsedValueKey(t *testing.T) {
	cases := []struct{ a, b string }{
		{"Black", "black"},
		{"  Black  ", "black"},
		{"Navy\t \n Blue", "navy blue"},
		{"NAVY  BLUE", "navy blue"},
		// NFC: a decomposed é (e + U+0301) and the precomposed one share a key.
		{"Café", "café"},
		{"Straße", "STRASSE"},
	}
	for _, c := range cases {
		if UsedValueKey(c.a) != UsedValueKey(c.b) {
			t.Errorf("key(%q)=%q != key(%q)=%q", c.a, UsedValueKey(c.a), c.b, UsedValueKey(c.b))
		}
	}
	different := []struct{ a, b string }{
		{"Black 6 C", "Black"},
		{"Blak", "Black"},
		{"Black-Navy", "Black Navy"},
	}
	for _, c := range different {
		if UsedValueKey(c.a) == UsedValueKey(c.b) {
			t.Errorf("key(%q) == key(%q); want different", c.a, c.b)
		}
	}
	if UsedValueKey(" \t ") != "" {
		t.Errorf("whitespace-only key not empty")
	}
}

func TestNormalizeUsedValueKeepsCase(t *testing.T) {
	if got := NormalizeUsedValue("  Navy \t  Blue "); got != "Navy Blue" {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeUsedValue("Café"); got != "Café" {
		t.Fatalf("NFC: got %q", got)
	}
}

func TestValidateUsedValueTarget(t *testing.T) {
	if _, err := ValidateUsedValueTarget("   "); err != ErrUsedValueEmpty {
		t.Fatalf("empty: %v", err)
	}
	if _, err := ValidateUsedValueTarget(strings.Repeat("ж", UsedValueMaxRunes+1)); err != ErrUsedValueTooLong {
		t.Fatalf("long: %v", err)
	}
	v, err := ValidateUsedValueTarget(" " + strings.Repeat("ж", UsedValueMaxRunes) + " ")
	if err != nil || v != strings.Repeat("ж", UsedValueMaxRunes) {
		t.Fatalf("max runes: %q %v", v, err)
	}
}

func TestFoldUsedValues(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got := FoldUsedValues([]UsedValueSpelling{
		{Value: "black", Count: 2, First: t0.Add(time.Hour)},
		{Value: "Black", Count: 3, First: t0.Add(2 * time.Hour)},
		{Value: "BLACK ", Count: 1, First: t0},
		{Value: "Navy", Count: 2, First: t0.Add(3 * time.Hour)},
		{Value: "navy", Count: 2, First: t0.Add(time.Minute)},
		{Value: "  ", Count: 9, First: t0},
		{Value: "Ecru", Count: 6, First: t0},
	})
	// Black and Ecru tie on count 6 → key asc. Navy/navy tie on count → the earliest stored wins.
	want := []UsedValue{
		{Value: "Black", Count: 6, Key: "black"},
		{Value: "Ecru", Count: 6, Key: "ecru"},
		{Value: "navy", Count: 4, Key: "navy"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

func TestRankUsedValuesOrdering(t *testing.T) {
	values := []UsedValue{
		{Value: "Black 6 C", Count: 9, Key: "black 6 c"},
		{Value: "Jet Black", Count: 7, Key: "jet black"},
		{Value: "Black", Count: 2, Key: "black"},
		{Value: "Blac", Count: 4, Key: "blac"},
		{Value: "Bleck", Count: 5, Key: "bleck"},
		{Value: "Navy", Count: 30, Key: "navy"},
		{Value: "Blackish", Count: 1, Key: "blackish"},
	}
	got := RankUsedValues(values, "  BLACK ", 0)
	var keys []string
	for _, v := range got {
		keys = append(keys, v.Key)
	}
	// exact → prefix (key or a word; count desc) → near (distance, then count: both are 1 edit away, bleck is used more) → nothing else.
	want := []string{"black", "black 6 c", "jet black", "blackish", "bleck", "blac"}
	if strings.Join(keys, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", keys, want)
	}

	// No query → count desc, limit applied.
	got = RankUsedValues(values, "", 2)
	if len(got) != 2 || got[0].Key != "navy" || got[1].Key != "black 6 c" {
		t.Fatalf("no query: %+v", got)
	}
}

func TestRankUsedValuesNearSpellingBounds(t *testing.T) {
	// Query key of 5 letters admits distance 1 only.
	short := []UsedValue{
		{Value: "Blakc", Count: 1, Key: "blakc"}, // transposition = 2 edits
		{Value: "Blck", Count: 1, Key: "blck"},   // 1 edit
	}
	got := RankUsedValues(short, "black", 10)
	if len(got) != 1 || got[0].Key != "blck" {
		t.Fatalf("short query: %+v", got)
	}
	// Six letters admit distance 2, not 3.
	long := []UsedValue{
		{Value: "Oarnge", Count: 1, Key: "oarnge"}, // transposition = 2 edits
		{Value: "Xrxnxe", Count: 1, Key: "xrxnxe"}, // 3 substitutions
	}
	got = RankUsedValues(long, "Orange", 10)
	keys := map[string]bool{}
	for _, v := range got {
		keys[v.Key] = true
	}
	if !keys["oarnge"] || keys["xrxnxe"] {
		t.Fatalf("long query: %+v", got)
	}
	if UsedValueNearDistance(5) != 1 || UsedValueNearDistance(6) != 2 || UsedValueNearDistance(1) != 1 {
		t.Fatalf("near distance bounds")
	}
	if d, ok := runeEditDistanceAtMost([]rune("kitten"), []rune("sitting"), 3); !ok || d != 3 {
		t.Fatalf("levenshtein kitten/sitting = %d %v", d, ok)
	}
	if _, ok := runeEditDistanceAtMost([]rune("kitten"), []rune("sitting"), 2); ok {
		t.Fatalf("levenshtein bound not enforced")
	}
}

func TestClampUsedValuesLimit(t *testing.T) {
	if ClampUsedValuesLimit(0) != 20 || ClampUsedValuesLimit(-3) != 20 || ClampUsedValuesLimit(51) != 50 || ClampUsedValuesLimit(7) != 7 {
		t.Fatal("clamp")
	}
}

func TestColorwayMainHex(t *testing.T) {
	cases := []struct{ palette, override, dict, want string }{
		{"#111111", "#222222", "#333333", "#111111"},
		{"", "#222222", "#333333", "#222222"},
		{"  ", " ", "#333333", "#333333"},
		{"", "", "", ""},
	}
	for _, c := range cases {
		if got := ColorwayMainHex(c.palette, c.override, c.dict); got != c.want {
			t.Errorf("ColorwayMainHex(%q,%q,%q)=%q want %q", c.palette, c.override, c.dict, got, c.want)
		}
	}
}
