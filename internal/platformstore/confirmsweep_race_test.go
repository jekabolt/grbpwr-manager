package platformstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// signUpPending makes one pending sign-up whose team expires an hour later while its letter lives a
// day: the window where a confirm and the pending sweep meet.
func signUpPending(t *testing.T, st *platformstore.Store, name string, now time.Time) platformstore.SignUpResult {
	t.Helper()
	// Team #1 is never swept; seed it so the sign-up gets a team of its own.
	if _, err := st.DB().Exec(`INSERT IGNORE INTO team (id, slug, name, status) VALUES (1, 'grbpwr', 'grbpwr', 'active')`); err != nil {
		t.Fatal(err)
	}
	res, err := st.SignUp(context.Background(), platformstore.SignUpParams{
		Email: name + "@x.io", PasswordHash: "h", TeamName: name, Slug: name, HandleBase: name,
		Now: now, PendingTTL: time.Hour, MaxLettersPerHour: 3,
		PasswordMatches: func(string) bool { return false },
		Letter: func(_ int64, team *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			tok := platformstore.NewToken{Purpose: "verify", TokenHash: "t-" + name, CodeHash: "c-" + name, ExpiresAt: now.Add(24 * time.Hour)}
			if team != nil {
				tok.TeamID = team.ID // as platformauth does: the letter names the team it confirms
			}
			return tok, platformstore.Letter{Template: "verify"}, nil
		},
		TermsVersion: "2026-11", FirstName: name, LastName: name,
	})
	if err != nil || !res.Created {
		t.Fatalf("sign-up %s = %+v, %v", name, res, err)
	}
	return res
}

func isDeadlock(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "1213") || strings.Contains(strings.ToLower(err.Error()), "deadlock"))
}

// The sign-up confirm and the pending sweep meet on an expired pending team: the sweep holds the
// team row and goes on to delete that team's letters while the confirm arrives. Both take the team
// row first, so the confirm waits for the sweep, then finds its letter gone: no deadlock, a clean
// "invalid letter" and nothing half made (teams-guard, 06.12).
func TestConfirmWaitsForPendingSweep(t *testing.T) {
	for _, path := range []string{"link", "code"} {
		t.Run(path, func(t *testing.T) {
			st := openFresh(t)
			ctx := context.Background()
			signedAt := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Hour)
			name := "race" + path
			su := signUpPending(t, st, name, signedAt)
			now := signedAt.Add(2 * time.Hour) // the team expired, the letter still lives

			locked, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			free := func() { releaseOnce.Do(func() { close(release) }) }
			undo := platformstore.SetSweepLockedHook(func(teamID int64) {
				if teamID == su.TeamID {
					close(locked)
					<-release
				}
			})
			defer undo()
			defer free() // a failed run must not leave the sweep's transaction open

			type sweepOut struct {
				n   int
				err error
			}
			swept := make(chan sweepOut, 1)
			go func() {
				n, err := st.SweepPendingTeams(ctx, now, 10)
				swept <- sweepOut{n, err}
			}()
			select {
			case <-locked:
			case <-time.After(10 * time.Second):
				t.Fatal("the sweep never locked the team")
			}

			confirmed := make(chan error, 1)
			go func() {
				handoff := platformstore.NewToken{Purpose: "handoff", TokenHash: "h-" + name, ExpiresAt: now.Add(time.Minute)}
				var err error
				if path == "link" {
					_, err = st.VerifyByLink(ctx, "t-"+name, now, handoff, "", platformstore.Review{})
				} else {
					_, err = st.VerifyByCode(ctx, platformstore.CodeAttempt{
						Email: name + "@x.io", Now: now, MaxRowAttempts: 5,
						Match:  func(_ int64, stored string) bool { return stored == "c-"+name },
						Fail:   func(c platformstore.CodeCounters) platformstore.CodeCounters { c.Failures++; return c },
						Locked: func(platformstore.CodeCounters) bool { return false },
					}, handoff, "", platformstore.Review{})
				}
				confirmed <- err
			}()
			// The confirm must queue on the team row the sweep holds.
			select {
			case err := <-confirmed:
				t.Fatalf("the confirm finished while the sweep held its team: %v", err)
			case <-time.After(400 * time.Millisecond):
			}
			free()

			var out sweepOut
			select {
			case out = <-swept:
			case <-time.After(30 * time.Second):
				t.Fatal("the sweep hung")
			}
			var cerr error
			select {
			case cerr = <-confirmed:
			case <-time.After(30 * time.Second):
				t.Fatal("the confirm hung")
			}
			if isDeadlock(out.err) || isDeadlock(cerr) {
				t.Fatalf("deadlock: sweep=%v confirm=%v", out.err, cerr)
			}
			if out.err != nil || out.n != 1 {
				t.Fatalf("sweep = %d, %v; want the team swept", out.n, out.err)
			}
			if !errors.Is(cerr, platformstore.ErrTokenInvalid) {
				t.Fatalf("confirm after the sweep = %v, want ErrTokenInvalid", cerr)
			}
			for _, q := range []string{
				fmt.Sprintf(`SELECT COUNT(*) FROM team WHERE id = %d`, su.TeamID),
				fmt.Sprintf(`SELECT COUNT(*) FROM team_member WHERE team_id = %d`, su.TeamID),
				fmt.Sprintf(`SELECT COUNT(*) FROM email_token WHERE user_id = %d`, su.UserID),
				fmt.Sprintf(`SELECT COUNT(*) FROM platform_user WHERE id = %d AND status <> 'pending'`, su.UserID),
			} {
				if n := countRows(t, st, q); n != 0 {
					t.Errorf("%s = %d, want 0", q, n)
				}
			}
		})
	}
}

// The sweep never queues behind a team row someone holds (a confirm, a re-sign-up): it skips it
// and leaves it to the next run.
func TestPendingSweepSkipsHeldTeam(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	signedAt := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Hour)
	su := signUpPending(t, st, "held", signedAt)
	now := signedAt.Add(2 * time.Hour)

	tx, err := st.DB().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	if err := tx.Get(&id, `SELECT id FROM team WHERE id = ? FOR UPDATE`, su.TeamID); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := st.SweepPendingTeams(sctx, now, 10)
	if err != nil || n != 0 {
		t.Fatalf("sweep with the team held = %d, %v; want it skipped at once", n, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := st.SweepPendingTeams(ctx, now, 10); err != nil || n != 1 {
		t.Fatalf("sweep after release = %d, %v", n, err)
	}
}
