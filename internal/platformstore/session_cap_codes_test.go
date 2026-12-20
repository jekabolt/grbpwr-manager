package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// fillSessions opens n sessions for uid after at, one millisecond apart, through the store (the cap
// runs on each).
func fillSessions(t *testing.T, st *platformstore.Store, uid int64, n int, at time.Time) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if err := st.CreateSession(context.Background(), fmt.Sprintf("sfill%010d%017d", uid, i), uid, 0, platformstore.SessionRoot, 0,
			at.Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
	}
}

// The cap evicts a console session with an unused operator-entry code issued from it: the code is
// spent with it, and the exchange is refused (no super session in a team outlives its console).
func TestCapEvictionSpendsTheChainsOperatorCode(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	console := "scapconsole000000000000000000000"
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES (?, ?, NULL, 'console', ?, ?)`,
		console, op, now.Add(-time.Hour), now.Add(-time.Hour))
	code := strings.Repeat("7", 64)
	if err := st.IssueOperatorEntry(ctx, op, console, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 2, TokenHash: code,
		ExpiresAt: now.Add(10 * time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	fillSessions(t, st, op, platformstore.MaxSessionsPerUser, now)
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ?`, console); got != 0 {
		t.Fatalf("the oldest console session survived the cap")
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, code); got != 0 {
		t.Fatalf("the evicted console's code is still unused")
	}
	if _, err := st.ExchangeOperatorHandoff(ctx, code, hsVerifier, 2, "scapop00000000000000000000000000", platformstore.SessionLiveness{}, now); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("exchange of the evicted console's code: %v", err)
	}

	// a code whose console row is gone (left by the old cap, before codes were spent with it)
	orphan := strings.Repeat("8", 64)
	s23Exec(t, st, `INSERT INTO email_token (user_id, team_id, purpose, token_hash, code_hash, code_attempts, expires_at, created_at, parent_sid)
VALUES (?, 2, 'handoff', ?, ?, 0, ?, ?, ?)`, op, orphan, hsChallenge, now.Add(10*time.Minute), now, "sgone000000000000000000000000000")
	if _, err := st.ExchangeOperatorHandoff(ctx, orphan, hsVerifier, 2, "scapop10000000000000000000000000", platformstore.SessionLiveness{}, now); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("exchange of a code without its console row: %v", err)
	}
	// and one whose console signed out
	live := "scaplive000000000000000000000000"
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES (?, ?, NULL, 'console', ?, ?)`,
		live, op, now, now)
	signedOut := strings.Repeat("9", 64)
	if err := st.IssueOperatorEntry(ctx, op, live, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 2, TokenHash: signedOut,
		ExpiresAt: now.Add(10 * time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	s23Exec(t, st, `UPDATE user_session SET revoked_at = ? WHERE sid = ?`, now, live)
	if _, err := st.ExchangeOperatorHandoff(ctx, signedOut, hsVerifier, 2, "scapop20000000000000000000000000", platformstore.SessionLiveness{}, now); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("exchange of a signed-out console's code: %v", err)
	}
}

// An operator's team session lives only while its console session does: an old row whose console
// is gone, or signed out, is not active (the edge checks SessionActive for op tokens).
func TestOperatorTeamSessionNeedsItsConsole(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	console, inTeam, orphan := "sheadconsole00000000000000000000", "sheadteam0000000000000000000000x", "sheadorphan00000000000000000000x"
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, parent_sid) VALUES
 (?, ?, NULL, 'console', ?, ?, NULL), (?, ?, 2, 'team', ?, ?, ?), (?, ?, 2, 'team', ?, ?, ?)`,
		console, op, now, now, inTeam, op, now, now, console, orphan, op, now, now, "sgone000000000000000000000000000")
	if ok, err := st.SessionActive(ctx, inTeam); err != nil || !ok {
		t.Fatalf("operator team session under a live console: %v %v", ok, err)
	}
	if ok, err := st.SessionActive(ctx, orphan); err != nil || ok {
		t.Fatalf("operator team session without its console row: %v %v", ok, err)
	}
	s23Exec(t, st, `UPDATE user_session SET revoked_at = ? WHERE sid = ?`, now, console)
	if ok, err := st.SessionActive(ctx, inTeam); err != nil || ok {
		t.Fatalf("operator team session after its console signed out: %v %v", ok, err)
	}
}

// Opening a child under a head and evicting that head run one at a time (the account row lock):
// a child committed while the cap waits is evicted with its head, never left behind it.
func TestCapWaitsForAChildBeingOpened(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	head, child := "sracehead0000000000000000000000x", "sracechild000000000000000000000x"
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES (?, ?, NULL, 'console', ?, ?)`,
		head, op, now.Add(-time.Hour), now.Add(-time.Hour))
	fillSessions(t, st, op, platformstore.MaxSessionsPerUser-2, now)

	// connection 1 opens a child under head, as an opener does: the account row first
	tx, err := st.DB().BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var locked int64
	if err := tx.Get(&locked, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, op); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, parent_sid)
VALUES (?, ?, 2, 'team', ?, ?, ?)`, child, op, now, now, head); err != nil {
		t.Fatal(err)
	}
	// connection 2 opens one more session: the user is now past the cap, the oldest chain goes
	done := make(chan error, 1)
	go func() {
		done <- st.CreateSession(ctx, "sracenew0000000000000000000000xx", op, 0, platformstore.SessionRoot, 0, now.Add(time.Minute))
	}()
	select {
	case err := <-done:
		t.Fatalf("the cap did not wait for the opener: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid IN (?, ?)`, head, child); got != 0 {
		t.Fatalf("%d rows of the evicted chain left (a child without its head)", got)
	}
}

// The other order: an eviction holding the account row makes an operator-entry exchange wait, and
// the exchange then sees its console gone and is refused.
func TestOperatorExchangeWaitsForAnEviction(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	console := "sracecons000000000000000000000xx"
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES (?, ?, NULL, 'console', ?, ?)`,
		console, op, now, now)
	code := strings.Repeat("6", 64)
	if err := st.IssueOperatorEntry(ctx, op, console, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 2, TokenHash: code,
		ExpiresAt: now.Add(10 * time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	// connection 1 evicts the console row under the account lock, the way the cap does, but
	// leaves the code (a cap that forgot it): only the head check refuses the exchange
	tx, err := st.DB().BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var locked int64
	if err := tx.Get(&locked, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, op); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM user_session WHERE sid = ?`, console); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.ExchangeOperatorHandoff(ctx, code, hsVerifier, 2, "sraceop00000000000000000000000xx", platformstore.SessionLiveness{}, now)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the exchange did not wait for the eviction: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("exchange after its console was evicted: %v", err)
	}
	if got := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND team_id = 2`, op); got != 0 {
		t.Fatalf("a team session was opened without its console")
	}
}
