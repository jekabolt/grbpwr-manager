package platformstore

import "testing"

func TestAICapDefault(t *testing.T) {
	for in, want := range map[string]struct {
		usd     string
		limited bool
	}{
		"":      {"20", true},
		"20":    {"20", true},
		"7.5":   {"7.5", true},
		"0":     {"0", false},
		"off":   {"0", false},
		" OFF ": {"0", false},
		"abc":   {"20", true}, // a typo never turns the cap off
		"-3":    {"20", true},
	} {
		got, limited := (Config{AICapUSD: in}).AICapDefault()
		if limited != want.limited || got.String() != want.usd {
			t.Errorf("%q = %s %v, want %s %v", in, got.String(), limited, want.usd, want.limited)
		}
	}
}
