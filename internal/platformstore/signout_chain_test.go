package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// What a device's log out must still end now that it no longer ends the whole account (S3 hostile
// pass): the code a confirmed sign-up hands off with, an operator's entries into teams from the
// console, and a Google connect in flight.

// confirmS3SignUp makes a pending sign-up, confirms it by its link with the root session root (no
// review: the hand-off code h-<name> is issued with the root session) and makes its team active, so
// the code can be exchanged.
func confirmS3SignUp(t *testing.T, st *platformstore.Store, name, root string, now time.Time) platformstore.SignUpResult {
	t.Helper()
	su := signUpPending(t, st, name, now)
	res, err := st.VerifyByLink(context.Background(), "t-"+name, now, root, platformstore.Review{})
	if err != nil || !res.RootSession {
		t.Fatalf("confirm %s = %+v, %v", name, res, err)
	}
	if countRows(t, st, "SELECT COUNT(*) FROM email_token WHERE purpose='handoff' AND user_id=?", su.UserID) != 0 {
		t.Fatal("confirmation issued a member code")
	}
	s23Exec(t, st, `UPDATE team SET status = 'active',db_name=CONCAT('lk_t_s3',id) WHERE id = ?`, su.TeamID)
	return su
}

func s3RootOut(uid int64, root string) platformstore.AccountSignOut {
	return platformstore.AccountSignOut{UserID: uid, SID: root, Audience: platformstore.SessionRoot}
}

// Finding 1: with SignupApproval off the confirm opens the root session and the hand-off code at
// once. Log out before the exchange expires the code; an exchange first opens a team session of the
// same device, which the log out ends.
func TestSignUpEntryEndsWithItsDevice(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	t.Run("log out before the exchange", func(t *testing.T) {
		st := openFresh(t)
		root, team := s3SID("vrootl"), s3SID("vteaml")
		su := confirmS3SignUp(t, st, "s3chainl", root, now)
		out, err := st.SignOutDevice(ctx, s3RootOut(su.UserID, root), now.Add(time.Second))
		if err != nil || !out.Valid || len(out.SIDs) != 1 {
			t.Fatalf("log out = %+v, %v", out, err)
		}
		if _, err := openMember(ctx, st, su.UserID, su.TeamID, root, team, now.Add(2*time.Second)); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("exchange after log out = %v, want ErrTokenInvalid", err)
		}
		if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, su.UserID) != 0 {
			t.Fatal("a session is live after log out")
		}
	})

	t.Run("exchange before the log out", func(t *testing.T) {
		st := openFresh(t)
		root, team := s3SID("vroote"), s3SID("vteame")
		su := confirmS3SignUp(t, st, "s3chaine", root, now)
		if _, err := openMember(ctx, st, su.UserID, su.TeamID, root, team, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		out, err := st.SignOutDevice(ctx, s3RootOut(su.UserID, root), now.Add(2*time.Second))
		if err != nil || !out.Valid || len(out.SIDs) != 2 {
			t.Fatalf("log out = %+v, %v", out, err)
		}
		if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, su.UserID) != 0 {
			t.Fatal("the team session the code opened outlived the log out")
		}
	})

	// Both at once: the log out holds the account FOR UPDATE, the exchange takes it FOR SHARE before
	// the code, so whichever goes first, nothing of the device is live afterwards.
	t.Run("log out during the exchange", func(t *testing.T) {
		st := openFresh(t)
		for i := range 6 {
			name := fmt.Sprintf("s3race%d", i)
			root, team := s3SID(fmt.Sprintf("vrr%d", i)), s3SID(fmt.Sprintf("vrt%d", i))
			su := confirmS3SignUp(t, st, name, root, now)
			var wg sync.WaitGroup
			var exErr, outErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, exErr = openMember(ctx, st, su.UserID, su.TeamID, root, team, now.Add(time.Second))
			}()
			go func() {
				defer wg.Done()
				_, outErr = st.SignOutDevice(ctx, s3RootOut(su.UserID, root), now.Add(time.Second))
			}()
			wg.Wait()
			if outErr != nil || (exErr != nil && !errors.Is(exErr, platformstore.ErrTokenInvalid)) {
				t.Fatalf("round %d: log out %v, exchange %v", i, outErr, exErr)
			}
			if n := countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, su.UserID); n != 0 {
				t.Fatalf("round %d: %d sessions live after log out (exchange %v)", i, n, exErr)
			}
		}
	})
}

const (
	s3Operator = 861
	s3TeamG    = 87
)

// seedS3Console: an operator with a console session, and an active team the operator is not a
// member of.
func seedS3Console(t *testing.T, st *platformstore.Store, now time.Time) {
	t.Helper()
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status, is_operator) VALUES
 (?, 's3-op@x.io', 's3-op', 'hash', 'active', 1)`, s3Operator)
	s23Exec(t, st, `INSERT INTO team (id, slug, name, db_name, status) VALUES (?, 's3-gamma', 'Gamma', 'lkb_t_s3gamma', 'active')`, s3TeamG)
	s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, cred_gen, created_at, last_seen_at) VALUES
	 (?, ?, NULL, 'console', 0, ?, ?)`, s3SID("console"), s3Operator, now, now)
}

func s3ConsoleCode(t *testing.T, st *platformstore.Store, c byte, now time.Time) string {
	t.Helper()
	hash := hex64(c)
	if err := st.IssueOperatorEntry(context.Background(), s3Operator, s3SID("console"),
		platformstore.NewToken{CodeHash: hsChallenge, TeamID: s3TeamG, TokenHash: hash, ExpiresAt: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, `SELECT COUNT(*) FROM email_token WHERE token_hash = ? AND parent_sid = ?`, hash, s3SID("console")) != 1 {
		t.Fatal("the operator's code is not on the console's device")
	}
	return hash
}

// Finding 2: an operator's code into a team is issued from the console session and the team session
// it opens belongs to that device. Log out of the console expires an unused code and ends the teams
// already entered; so does a log out from one of those teams (the same device).
func TestOperatorEntryEndsWithTheConsole(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	console := platformstore.AccountSignOut{UserID: s3Operator, SID: s3SID("console"), Audience: platformstore.SessionConsole}

	t.Run("log out before the exchange", func(t *testing.T) {
		st := openFresh(t)
		seedS3Console(t, st, now)
		code := s3ConsoleCode(t, st, '5', now)
		out, err := st.SignOutDevice(ctx, console, now.Add(time.Second))
		if err != nil || !out.Valid || len(out.SIDs) != 1 {
			t.Fatalf("console log out = %+v, %v", out, err)
		}
		if _, err := st.ExchangeOperatorHandoff(ctx, code, hsVerifier, s3TeamG, s3SID("opteam"), platformstore.SessionLiveness{}, now.Add(2*time.Second)); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("operator exchange after log out = %v, want ErrTokenInvalid", err)
		}
	})

	t.Run("exchange before the log out", func(t *testing.T) {
		st := openFresh(t)
		seedS3Console(t, st, now)
		if _, err := st.ExchangeOperatorHandoff(ctx, s3ConsoleCode(t, st, '5', now), hsVerifier, s3TeamG, s3SID("opteam"), platformstore.SessionLiveness{}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE sid = ? AND parent_sid = ?`, s3SID("opteam"), s3SID("console")) != 1 {
			t.Fatal("the operator's team session is not on the console's device")
		}
		unused := s3ConsoleCode(t, st, '6', now)
		out, err := st.SignOutDevice(ctx, console, now.Add(2*time.Second))
		if err != nil || !out.Valid || len(out.SIDs) != 2 {
			t.Fatalf("console log out = %+v, %v", out, err)
		}
		if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, s3Operator) != 0 {
			t.Fatal("a team entered from the console outlived its log out")
		}
		if _, err := st.ExchangeOperatorHandoff(ctx, unused, hsVerifier, s3TeamG, s3SID("opteam2"), platformstore.SessionLiveness{}, now.Add(3*time.Second)); !errors.Is(err, platformstore.ErrTokenInvalid) {
			t.Fatalf("unused code after the console log out = %v, want ErrTokenInvalid", err)
		}
	})

	t.Run("log out from the entered team", func(t *testing.T) {
		st := openFresh(t)
		seedS3Console(t, st, now)
		if _, err := st.ExchangeOperatorHandoff(ctx, s3ConsoleCode(t, st, '5', now), hsVerifier, s3TeamG, s3SID("opteam"), platformstore.SessionLiveness{}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		out, err := st.SignOutDevice(ctx, platformstore.AccountSignOut{UserID: s3Operator, SID: s3SID("opteam"), TeamID: s3TeamG,
			Audience: platformstore.SessionTeam, Operator: true}, now.Add(2*time.Second))
		if err != nil || !out.Valid || len(out.SIDs) != 2 {
			t.Fatalf("operator team log out = %+v, %v", out, err)
		}
		if countRows(t, st, `SELECT COUNT(*) FROM user_session WHERE user_id = ? AND revoked_at IS NULL`, s3Operator) != 0 {
			t.Fatal("the console outlived a log out of its device")
		}
	})
}

// Finding 3: a Google connect belongs to the session that started it. A log out of that device at
// any step of the flow — after the ticket is spent and before the state is stored, or after the
// state is spent and before the connect commits — refuses the connect; another device's log out
// does not.
func TestGoogleConnectEndsWithItsDevice(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	const uid = 871
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status, created_at) VALUES
 (?, 's3-gl@x.io', 's3-gl', 'hash', 'active', NOW(3) - INTERVAL 1 DAY)`, uid)
	for _, d := range []string{"glA", "glB", "glC", "glD"} {
		s23Exec(t, st, `INSERT INTO user_session (sid, user_id, aud, created_at, last_seen_at) VALUES (?, ?, 'root', ?, ?)`,
			s3SID(d), uid, now, now)
	}
	google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-871", Email: "s3gl@gmail.com",
		EmailVerified: true, EmailAuthoritative: true}
	started := now.Add(-time.Minute)
	logOut := func(d string) {
		t.Helper()
		if out, err := st.SignOutDevice(ctx, s3RootOut(uid, s3SID(d)), now); err != nil || !out.Valid {
			t.Fatalf("log out %s = %+v, %v", d, out, err)
		}
	}
	// connect runs a connect started on device d to its completion; between runs after the ticket
	// is spent (before the state is stored), beforeCommit after the state is spent.
	connect := func(c byte, d string, between, beforeCommit func()) error {
		t.Helper()
		if err := st.CreateLinkTicket(ctx, hex64(c), uid, s3SID(d), "", now); err != nil {
			t.Fatal(err)
		}
		lt, err := st.ConsumeLinkTicket(ctx, hex64(c), now)
		if err != nil || lt.UserID != uid || lt.SID != s3SID(d) {
			t.Fatalf("ticket = %+v, %v", lt, err)
		}
		if between != nil {
			between()
		}
		if err := st.CreateOAuthState(ctx, platformstore.OAuthState{StateHash: hex64(c + 1), BinderHash: hex64(c + 2),
			Provider: platformstore.ProviderGoogle, Target: platformstore.OAuthTargetLink, PKCEVerifier: "verifier", Nonce: "nonce",
			LinkUserID: lt.UserID, LinkSID: lt.SID}, now); err != nil {
			t.Fatal(err)
		}
		row, err := st.ConsumeOAuthState(ctx, hex64(c+1), now)
		if err != nil || row.LinkSID != s3SID(d) {
			t.Fatalf("state = %+v, %v", row, err)
		}
		if beforeCommit != nil {
			beforeCommit()
		}
		return st.CompleteGoogleLink(ctx, row.LinkUserID, row.LinkSID, google, started, now)
	}
	linked := func() int {
		return countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ? AND provider = 'google'`, uid)
	}

	if err := connect('a', "glA", func() { logOut("glA") }, nil); !errors.Is(err, platformstore.ErrTokenInvalid) || linked() != 0 {
		t.Fatalf("log out before the state was stored: connect = %v, %d identities", err, linked())
	}
	if err := connect('d', "glB", nil, func() { logOut("glB") }); !errors.Is(err, platformstore.ErrTokenInvalid) || linked() != 0 {
		t.Fatalf("log out after the state was spent: connect = %v, %d identities", err, linked())
	}
	if err := st.CompleteGoogleLink(ctx, uid, "", google, started, now); !errors.Is(err, platformstore.ErrTokenInvalid) || linked() != 0 {
		t.Fatalf("a connect without its session = %v, %d identities", err, linked())
	}
	if err := connect('g', "glC", nil, func() { logOut("glD") }); err != nil || linked() != 1 {
		t.Fatalf("another device's log out: connect = %v, %d identities", err, linked())
	}
}

// Second pass, finding 5: ending one device ends only the Google connects its sessions started.
// Devices A and B (a root with a team session each) both have a connect in flight — one at the
// ticket, one with its state stored — and A is ended each way the account can end it: its own log
// out, «sign out» of it from B (SignOutRoot) and «sign out the others» from B. B's connect then
// completes; A's tickets and states are spent and a connect A started, even one whose state was
// spent before, does not complete.
func TestGoogleConnectOutlivesAnotherDeviceSignOut(t *testing.T) {
	const uid = 872
	ends := []struct {
		name string
		end  func(context.Context, *platformstore.Store, time.Time) error
	}{
		{"log out", func(ctx context.Context, st *platformstore.Store, now time.Time) error {
			out, err := st.SignOutDevice(ctx, s3RootOut(uid, s3SID("cnA")), now)
			if err == nil && !out.Valid {
				err = errors.New("log out found no session")
			}
			return err
		}},
		{"sign out from another device", func(ctx context.Context, st *platformstore.Store, now time.Time) error {
			_, err := st.SignOutRoot(ctx, s3SID("cnA"), uid, now)
			return err
		}},
		{"sign out the others", func(ctx context.Context, st *platformstore.Store, now time.Time) error {
			_, err := st.SignOutOtherDevices(ctx, uid, s3SID("cnB"), s23Live(now), now)
			return err
		}},
	}
	for _, e := range ends {
		t.Run(e.name, func(t *testing.T) {
			st := openFresh(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Millisecond)
			s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status, created_at) VALUES
 (?, 's3-cn@x.io', 's3-cn', 'hash', 'active', NOW(3) - INTERVAL 1 DAY)`, uid)
			s23Exec(t, st, `INSERT INTO user_session (sid, user_id, team_id, aud, parent_sid, created_at, last_seen_at) VALUES
 (?, ?, NULL, 'root', NULL, ?, ?), (?, ?, 88, 'team', ?, ?, ?), (?, ?, NULL, 'root', NULL, ?, ?), (?, ?, 88, 'team', ?, ?, ?)`,
				s3SID("cnA"), uid, now, now, s3SID("cnAt"), uid, s3SID("cnA"), now, now,
				s3SID("cnB"), uid, now, now, s3SID("cnBt"), uid, s3SID("cnB"), now, now)
			state := func(c byte, by string) {
				t.Helper()
				if err := st.CreateOAuthState(ctx, platformstore.OAuthState{StateHash: hex64(c), BinderHash: hex64(c + 1),
					Provider: platformstore.ProviderGoogle, Target: platformstore.OAuthTargetLink, PKCEVerifier: "verifier", Nonce: "nonce",
					LinkUserID: uid, LinkSID: s3SID(by)}, now); err != nil {
					t.Fatal(err)
				}
			}
			for c, by := range map[byte]string{'a': "cnAt", 'c': "cnBt"} {
				if err := st.CreateLinkTicket(ctx, hex64(c), uid, s3SID(by), "", now); err != nil {
					t.Fatal(err)
				}
			}
			state('e', "cnA")
			state('g', "cnB")
			// A connect A's team session started whose state was spent before A ends (Google's
			// callback still on its way).
			state('i', "cnAt")
			if _, err := st.ConsumeOAuthState(ctx, hex64('i'), now); err != nil {
				t.Fatal(err)
			}
			google := platformstore.ProviderSignIn{Provider: platformstore.ProviderGoogle, Subject: "g-872", Email: "s3cn@gmail.com",
				EmailVerified: true, EmailAuthoritative: true}
			started := now.Add(-time.Minute)

			if err := e.end(ctx, st, now); err != nil {
				t.Fatal(err)
			}

			// Device A: every connect it started is over.
			if _, err := st.ConsumeLinkTicket(ctx, hex64('a'), now); !errors.Is(err, platformstore.ErrTokenInvalid) {
				t.Fatalf("device A's ticket after it ended = %v, want ErrTokenInvalid", err)
			}
			if _, err := st.ConsumeOAuthState(ctx, hex64('e'), now); !errors.Is(err, platformstore.ErrOAuthStateInvalid) {
				t.Fatalf("device A's state after it ended = %v, want ErrOAuthStateInvalid", err)
			}
			for _, by := range []string{"cnAt", "cnA"} {
				if err := st.CompleteGoogleLink(ctx, uid, s3SID(by), google, started, now); !errors.Is(err, platformstore.ErrTokenInvalid) {
					t.Fatalf("a connect %s started completed after its device ended: %v", by, err)
				}
			}
			if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ?`, uid); n != 0 {
				t.Fatalf("%d identities after device A's connects", n)
			}

			// Device B: its ticket and its state are still good, and its connect completes.
			lt, err := st.ConsumeLinkTicket(ctx, hex64('c'), now)
			if err != nil || lt.SID != s3SID("cnBt") {
				t.Fatalf("device B's ticket = %+v, %v", lt, err)
			}
			row, err := st.ConsumeOAuthState(ctx, hex64('g'), now)
			if err != nil || row.LinkSID != s3SID("cnB") {
				t.Fatalf("device B's state = %+v, %v", row, err)
			}
			if err := st.CompleteGoogleLink(ctx, row.LinkUserID, row.LinkSID, google, started, now); err != nil {
				t.Fatalf("device B's connect = %v", err)
			}
			if n := countRows(t, st, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ? AND provider = 'google'`, uid); n != 1 {
				t.Fatalf("%d google identities after device B's connect", n)
			}
		})
	}
}

// 0024 adds the two session columns once and is a no-op on a re-run under the servers' ANSI
// sql_mode; a ticket and a state from before it keep NULL there.
func TestLinkSessionMigrationReruns(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (881, 's3-mig@x.io', 's3-mig', 'hash', 'active')`)
	s23Exec(t, st, `INSERT INTO oauth_link_ticket (ticket_hash, user_id, expires_at) VALUES (REPEAT('m', 64), 881, '2030-01-01 00:00:00')`)
	raw, err := os.ReadFile("sql/0024_link_session.sql")
	if err != nil {
		t.Fatal(err)
	}
	up := string(raw)
	up = up[strings.Index(up, "-- +migrate Up"):strings.Index(up, "-- +migrate Down")]
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SET SESSION sql_mode = 'ANSI'`); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		for _, q := range strings.Split(up, ";\n") {
			if strings.TrimSpace(stripComments(q)) == "" {
				continue
			}
			if _, err := conn.ExecContext(ctx, q); err != nil {
				t.Fatalf("round %d: %v\n%s", round, err, q)
			}
		}
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE()
AND ((TABLE_NAME = 'oauth_link_ticket' AND COLUMN_NAME = 'sid') OR (TABLE_NAME = 'oauth_state' AND COLUMN_NAME = 'link_sid'))
AND COLUMN_TYPE = 'char(32)' AND IS_NULLABLE = 'YES' AND COLUMN_DEFAULT IS NULL`); n != 2 {
		t.Fatalf("%d of 2 session columns as specified", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM oauth_link_ticket WHERE user_id = 881 AND sid IS NULL`); n != 1 {
		t.Fatal("a ticket from before 0024 changed")
	}
	// Such a ticket is spent like any other and names no session, so its connect cannot complete.
	lt, err := st.ConsumeLinkTicket(ctx, strings.Repeat("m", 64), time.Now())
	if err != nil || lt.UserID != 881 || lt.SID != "" {
		t.Fatalf("an old ticket = %+v, %v", lt, err)
	}
}

func openMember(ctx context.Context, st *platformstore.Store, uid, tid int64, root, sid string, now time.Time) (platformstore.SessionHead, error) {
	var handle, slug string
	if err := st.DB().QueryRowContext(ctx, "SELECT u.handle,t.slug FROM platform_user u CROSS JOIN team t WHERE u.id=? AND t.id=?", uid, tid).Scan(&handle, &slug); err != nil {
		return platformstore.SessionHead{}, err
	}
	var head platformstore.SessionHead
	policy := platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 60, BlockFor: time.Hour}
	_, _, err := st.EnterWorkspace(ctx, platformstore.WorkspaceEntry{UserID: uid, Handle: handle, RootSID: root, SID: sid, Slug: slug, Now: now,
		Live: platformstore.SessionLiveness{RootNotBefore: now.Add(-30 * 24 * time.Hour)}, AccountKey: strings.Repeat("a", 64), IPKey: strings.Repeat("b", 64), AccountPolicy: policy, IPPolicy: policy,
		Mint: func(g platformstore.WorkspaceGrant) (string, error) { head = g.Head; return "issued", nil }})
	return head, err
}
