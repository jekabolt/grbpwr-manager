package platformstore_test

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Migration 0029 narrows the open member invites sent before the workshop rule to their workshop
// sections (Codex on #183, finding 2b): the old default (write on every section) is not accepted
// any more. Owner invites, accepted and revoked invites are not touched; a second run changes
// nothing.
func TestOpenInvitesNarrowedToWorkshop(t *testing.T) {
	st := openFresh(t)
	seedConsole(t, st)
	wide := `[{"section":"products","access":"write"},{"section":"tasks","access":"write"},{"section":"files","access":"read"},{"section":"accounting","access":"write"},{"section":"dictionaries","access":"write"}]`
	if _, err := st.DB().Exec(`INSERT INTO team_invite (id, team_id, email, role, permissions, token_hash, invited_by, expires_at, created_at, accepted_at, revoked_at) VALUES
 (901, 2, 'old@x.io', 'member', ?, 'h901', 101, NOW() + INTERVAL 1 DAY, NOW(), NULL, NULL),
 (902, 2, 'boss@x.io', 'owner', ?, 'h902', 101, NOW() + INTERVAL 1 DAY, NOW(), NULL, NULL),
 (903, 2, 'took@x.io', 'member', ?, 'h903', 101, NOW() + INTERVAL 1 DAY, NOW(), NOW(), NULL),
 (904, 2, 'gone@x.io', 'member', ?, 'h904', 101, NOW() + INTERVAL 1 DAY, NOW(), NULL, NOW()),
 (905, 2, 'none@x.io', 'member', '[{"section":"products","access":"write"}]', 'h905', 101, NOW() + INTERVAL 1 DAY, NOW(), NULL, NULL)`,
		wide, wide, wide, wide); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("sql/0029_open_invites_workshop.sql")
	if err != nil {
		t.Fatal(err)
	}
	up := strings.SplitN(strings.SplitN(string(b), "-- +migrate Down", 2)[0], "-- +migrate Up", 2)[1]
	sections := func(id int) string {
		t.Helper()
		var v string
		if err := st.DB().Get(&v, `SELECT COALESCE(GROUP_CONCAT(CONCAT(jt.section, ':', jt.access) ORDER BY jt.section), '')
FROM team_invite i, JSON_TABLE(i.permissions, '$[*]' COLUMNS (section VARCHAR(64) PATH '$.section', access VARCHAR(16) PATH '$.access')) jt
WHERE i.id = ?`, id); err != nil {
			t.Fatal(err)
		}
		return v
	}
	const wideSet = "accounting:write,dictionaries:write,files:read,products:write,tasks:write"
	for run := 1; run <= 2; run++ {
		if _, err := st.DB().ExecContext(context.Background(), up); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for id, want := range map[int]string{
			901: "dictionaries:write,files:read,tasks:write",
			902: wideSet, 903: wideSet, 904: wideSet,
			905: "",
		} {
			if got := sections(id); got != want {
				t.Fatalf("run %d: invite %d sections = %q, want %q", run, id, got, want)
			}
		}
	}
}
