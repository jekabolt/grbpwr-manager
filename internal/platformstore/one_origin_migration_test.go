package platformstore_test

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"
)

func TestOneOriginMigration(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	alreadyRevoked := now.Add(-90 * time.Minute)

	for _, q := range []string{
		`INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES
 (1001, 'member@x.io', 'cutover-member', 'hash', 'active', 0),
 (1002, 'operator@x.io', 'cutover-operator', 'hash', 'active', 1)`,
		`INSERT INTO team (id, slug, name, db_name, status) VALUES
 (1001, 'cutover-team', 'Cutover team', 'lkb_t_cutover', 'active')`,
	} {
		if _, err := st.DB().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO user_session
 (sid, user_id, team_id, aud, parent_sid, created_at, last_seen_at, revoked_at, rights_revoked_at) VALUES
 (?, 1001, NULL, 'root', NULL, ?, ?, NULL, NULL),
 (?, 1001, 1001, 'team', ?, ?, ?, NULL, NULL),
 (?, 1001, 1001, 'team', NULL, ?, ?, NULL, NULL),
 (?, 1001, NULL, 'root', ?, ?, ?, NULL, NULL),
 (?, 1002, NULL, 'console', NULL, ?, ?, NULL, NULL),
 (?, 1002, 1001, 'team', ?, ?, ?, NULL, NULL),
	 (?, 1001, 1001, 'team', NULL, ?, ?, ?, ?),
 (?, 1001, NULL, 'root', NULL, ?, ?, NULL, NULL)`,
		sid("cutover-root"), now.Add(-time.Hour), now.Add(-time.Minute),
		sid("cutover-workspace"), sid("cutover-root"), now.Add(-45*time.Minute), now.Add(-time.Minute),
		sid("cutover-bridge-head"), now.Add(-30*time.Minute), now.Add(-time.Minute),
		sid("cutover-limited-root"), sid("cutover-bridge-head"), now.Add(-20*time.Minute), now.Add(-time.Minute),
		sid("cutover-console"), now.Add(-time.Hour), now.Add(-time.Minute),
		sid("cutover-operator-team"), sid("cutover-console"), now.Add(-15*time.Minute), now.Add(-time.Minute),
		sid("cutover-already-out"), now.Add(-2*time.Hour), now.Add(-2*time.Hour), alreadyRevoked, alreadyRevoked,
		sid("cutover-expired-root"), now.Add(-31*24*time.Hour), now.Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO email_token
 (user_id, team_id, purpose, token_hash, expires_at, used_at, parent_sid) VALUES
 (1001, 1001, 'handoff', REPEAT('a', 64), ?, NULL, ?),
 (1001, NULL, 'signin', REPEAT('b', 64), ?, NULL, ?),
 (1001, NULL, 'verify', REPEAT('c', 64), ?, NULL, NULL),
 (1001, NULL, 'reset', REPEAT('d', 64), ?, NULL, NULL),
 (1001, 1001, 'handoff', REPEAT('e', 64), ?, ?, ?)`,
		now.Add(time.Hour), sid("cutover-root"),
		now.Add(time.Hour), sid("cutover-bridge-head"),
		now.Add(time.Hour), now.Add(time.Hour),
		now.Add(time.Hour), alreadyRevoked, sid("cutover-root")); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile("sql/0032_one_origin.sql")
	if err != nil {
		t.Fatal(err)
	}
	up := strings.SplitN(strings.SplitN(string(raw), "-- +migrate Down", 2)[0], "-- +migrate Up", 2)[1]
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET SESSION sql_mode = 'ANSI'`); err != nil {
		t.Fatal(err)
	}
	apply := func(round int) {
		t.Helper()
		for _, q := range strings.Split(up, ";\n") {
			if strings.TrimSpace(stripComments(q)) == "" {
				continue
			}
			if _, err := conn.ExecContext(ctx, q); err != nil {
				t.Fatalf("round %d: %v\n%s", round, err, q)
			}
		}
	}

	type sessionState struct {
		SID     string       `db:"sid"`
		Revoked sql.NullTime `db:"revoked_at"`
		Rights  sql.NullTime `db:"rights_revoked_at"`
	}
	sessions := func() map[string]sessionState {
		t.Helper()
		var rows []sessionState
		if err := st.DB().SelectContext(ctx, &rows, `SELECT sid, revoked_at, rights_revoked_at FROM user_session ORDER BY sid`); err != nil {
			t.Fatal(err)
		}
		out := make(map[string]sessionState, len(rows))
		for _, row := range rows {
			out[row.SID] = row
		}
		return out
	}
	type codeState struct {
		Hash string       `db:"token_hash"`
		Used sql.NullTime `db:"used_at"`
	}
	codes := func() map[string]codeState {
		t.Helper()
		var rows []codeState
		if err := st.DB().SelectContext(ctx, &rows, `SELECT token_hash, used_at FROM email_token ORDER BY token_hash`); err != nil {
			t.Fatal(err)
		}
		out := make(map[string]codeState, len(rows))
		for _, row := range rows {
			out[row.Hash] = row
		}
		return out
	}

	apply(1)
	firstSessions, firstCodes := sessions(), codes()
	for _, name := range []string{"cutover-root", "cutover-workspace", "cutover-bridge-head", "cutover-limited-root", "cutover-operator-team", "cutover-expired-root"} {
		row := firstSessions[sid(name)]
		if !row.Revoked.Valid || row.Rights.Valid {
			t.Errorf("%s after cutover: revoked=%v rights=%v", name, row.Revoked, row.Rights)
		}
	}
	if row := firstSessions[sid("cutover-console")]; row.Revoked.Valid || row.Rights.Valid {
		t.Errorf("console after cutover: revoked=%v rights=%v", row.Revoked, row.Rights)
	}
	if row := firstSessions[sid("cutover-already-out")]; !row.Revoked.Valid || !row.Revoked.Time.Equal(alreadyRevoked) || row.Rights.Valid {
		t.Errorf("already revoked session changed: revoked=%v rights=%v", row.Revoked, row.Rights)
	}
	for _, hash := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		if !firstCodes[hash].Used.Valid {
			t.Errorf("cutover code %q was not spent", hash[:1])
		}
	}
	for _, hash := range []string{strings.Repeat("c", 64), strings.Repeat("d", 64)} {
		if firstCodes[hash].Used.Valid {
			t.Errorf("retained code %q was spent", hash[:1])
		}
	}
	if row := firstCodes[strings.Repeat("e", 64)]; !row.Used.Valid || !row.Used.Time.Equal(alreadyRevoked) {
		t.Errorf("already used code changed: %v", row.Used)
	}

	apply(2)
	secondSessions, secondCodes := sessions(), codes()
	for sid, first := range firstSessions {
		second := secondSessions[sid]
		if first.Revoked.Valid != second.Revoked.Valid || (first.Revoked.Valid && !first.Revoked.Time.Equal(second.Revoked.Time)) ||
			first.Rights.Valid != second.Rights.Valid || (first.Rights.Valid && !first.Rights.Time.Equal(second.Rights.Time)) {
			t.Errorf("second run changed session %s: first=%+v second=%+v", sid, first, second)
		}
	}
	for hash, first := range firstCodes {
		second := secondCodes[hash]
		if first.Used.Valid != second.Used.Valid || (first.Used.Valid && !first.Used.Time.Equal(second.Used.Time)) {
			t.Errorf("second run changed code %q: first=%v second=%v", hash[:1], first.Used, second.Used)
		}
	}
}
