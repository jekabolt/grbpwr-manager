package platformstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// A hand-off issued minutes before the session it came from ends is refused once that session is
// past its own lifetime, even unrevoked: a console's operator code does not open a super session
// after the console's hour, nor a root's code a team session after the root's term. While the head
// is live the exchange answers it, so the token is cut to it (a code always has a parent:
// IssueHandoff refuses one without).
func TestHandoffRefusedPastItsHead(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, _, op := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Second)
	const ttl = time.Hour
	at := func(d time.Duration) platformstore.SessionLiveness {
		x := now.Add(d)
		return platformstore.SessionLiveness{RootNotBefore: x.Add(-30 * 24 * time.Hour), TeamNotBefore: x.Add(-ttl), ConsoleNotBefore: x.Add(-ttl)}
	}
	code := func(c string) string { return strings.Repeat(c, 64) }
	issue := func(uid int64, parent, c string) {
		t.Helper()
		if err := st.IssueHandoff(ctx, uid, parent, platformstore.NewToken{CodeHash: hsChallenge, TeamID: 2, TokenHash: code(c),
			ExpiresAt: now.Add(10 * time.Minute)}, now); err != nil {
			t.Fatal(err)
		}
	}

	// The console opened 55 minutes ago: five minutes left.
	console := "sheadconsole00000000000000000000"
	consoleAt := now.Add(-55 * time.Minute)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen, created_at, last_seen_at) VALUES (?, ?, NULL, 'console', 0, ?, ?)`,
		console, op, consoleAt, consoleAt)
	issue(op, console, "a")
	if _, err := st.ExchangeOperatorHandoff(ctx, code("a"), hsVerifier, 2, "sheadop0000000000000000000000000", at(6*time.Minute),
		now.Add(6*time.Minute)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("operator code after its console's hour = %v, want ErrTokenInvalid", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND used_at IS NULL`, code("a")); n != 0 {
		t.Fatalf("the refused operator code survived")
	}
	issue(op, console, "c")
	res, err := st.ExchangeOperatorHandoff(ctx, code("c"), hsVerifier, 2, "sheadop1000000000000000000000000", at(time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("operator code within its console's hour: %v", err)
	}
	if res.Console.Aud != platformstore.SessionConsole || !res.Console.CreatedAt.Equal(consoleAt) {
		t.Fatalf("console head = %+v, want console at %v", res.Console, consoleAt)
	}

	// Ann's root session ends in five minutes (a 30-day term).
	root := "sheadroot00000000000000000000000"
	rootAt := now.Add(-30*24*time.Hour + 5*time.Minute)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at) VALUES (?, ?, NULL, 'root', ?, ?)`,
		root, ann, rootAt, rootAt)
	issue(ann, root, "b")
	if _, err := st.ExchangeHandoff(ctx, code("b"), hsVerifier, 2, "sheadteam0000000000000000000000x", at(6*time.Minute),
		now.Add(6*time.Minute)); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("hand-off after its root's term = %v, want ErrTokenInvalid", err)
	}
	hr, err := st.ExchangeHandoff(ctx, code("b"), hsVerifier, 2, "sheadteam1000000000000000000000x", at(time.Minute), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("hand-off within its root's term: %v", err)
	}
	if hr.Bridge != nil || hr.Head == nil || hr.Head.Aud != platformstore.SessionRoot || !hr.Head.CreatedAt.Equal(rootAt) {
		t.Fatalf("root head = %+v bridge %+v, want the root at %v", hr.Head, hr.Bridge, rootAt)
	}
}
