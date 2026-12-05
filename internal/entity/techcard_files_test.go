package entity

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTechCardFolderNames(t *testing.T) {
	cases := []struct{ got, want string }{
		{TechCardCollectionKey("  SS26   Main "), "ss26 main"},
		{TechCardCollectionKey("   "), ""},
		{TechCardCollectionFolderName(TechCardCollectionKey("")), TechCardNoCollectionFolder},
		{TechCardCollectionFolderName("fw26/27"), "fw26-27"},
		{TechCardItemFolderName("GR-012", "Wool  Coat"), "gr-012 wool coat"},
		{TechCardItemFolderName("GR-012", ""), "gr-012"},
		{TechCardItemFolderName(" ", "Coat"), "coat"},
		{TechCardItemFolderName("", ""), TechCardUntitledFolder},
		{TechCardItemFolderName("a/b", "tab\there"), "a-b tab here"},
		{TechCardFittingFolderName(time.Date(2026, 10, 21, 15, 0, 0, 0, time.UTC)), "2026-10-21"},
		{LibraryFolderNameCandidate("2026-10-21", 1), "2026-10-21"},
		{LibraryFolderNameCandidate("2026-10-21", 2), "2026-10-21 (2)"},
	}
	for i, c := range cases {
		if c.got != c.want {
			t.Errorf("case %d: got %q, want %q", i, c.got, c.want)
		}
	}
	long := strings.Repeat("x", LibraryFolderNameMaxLen+10)
	if n := utf8.RuneCountInString(TechCardItemFolderName(long, "")); n != LibraryFolderNameMaxLen {
		t.Errorf("item name not cut to the limit: %d runes", n)
	}
	if c := LibraryFolderNameCandidate(long, 12); utf8.RuneCountInString(c) != LibraryFolderNameMaxLen || !strings.HasSuffix(c, " (12)") {
		t.Errorf("suffixed candidate %q is over the limit or lost its suffix", c)
	}
	if k := TechCardCollectionKey(strings.Repeat("y", 300)); utf8.RuneCountInString(k) != TechCardCollectionKeyMaxLen {
		t.Errorf("collection key not cut to the column: %d runes", utf8.RuneCountInString(k))
	}
}
