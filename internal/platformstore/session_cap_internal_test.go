package platformstore

import (
	"database/sql"
	"slices"
	"testing"
)

func capRow(sid, parent string, revoked bool) cappedSession {
	return cappedSession{SID: sid, ParentSID: sql.NullString{String: parent, Valid: parent != ""}, Revoked: revoked}
}

func TestSessionsPastCap(t *testing.T) {
	cases := []struct {
		name  string
		rows  []cappedSession
		keep  string
		limit int
		want  []string
	}{
		{"under the cap", []cappedSession{capRow("a", "", false), capRow("n", "", false)}, "n", 2, nil},
		{"the oldest goes with everything under it",
			[]cappedSession{capRow("head", "", false), capRow("old", "", false), capRow("child", "head", false), capRow("n", "", false)},
			"n", 3, []string{"head", "child"}},
		{"a revoked branch goes before an older live one",
			[]cappedSession{capRow("live", "", false), capRow("dead", "", true), capRow("deadkid", "dead", true), capRow("n", "", false)},
			"n", 2, []string{"dead", "deadkid"}},
		{"a branch with one live row is not revoked through",
			[]cappedSession{capRow("old", "", false), capRow("dead", "", true), capRow("kid", "dead", false), capRow("n", "", false)},
			"n", 3, []string{"old"}},
		{"the new session's head is never evicted, its oldest sibling is",
			[]cappedSession{capRow("head", "", false), capRow("sib1", "head", false), capRow("sib2", "head", false), capRow("n", "head", false)},
			"n", 3, []string{"sib1"}},
		{"a row whose parent row is gone is a branch of its own",
			[]cappedSession{capRow("orphan", "gone", false), capRow("old", "", false), capRow("n", "", false)},
			"n", 2, []string{"orphan"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sessionsPastCap(c.rows, c.keep, c.limit)
			if !slices.Equal(got, c.want) {
				t.Fatalf("evicted %v, want %v", got, c.want)
			}
			for _, x := range got {
				if x == c.keep {
					t.Fatal("the new session was evicted")
				}
			}
		})
	}
}
