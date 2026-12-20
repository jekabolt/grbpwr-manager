package platformstore_test

import (
	"context"
	"crypto/sha256"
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
			undo := st.SetSweepLockedHook(func(teamID int64) {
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
				handoff := platformstore.NewToken{Purpose: "handoff", CodeHash: hsChallenge, TokenHash: "h-" + name, ExpiresAt: now.Add(time.Minute)}
				var err error
				if path == "link" {
					_, err = st.VerifyByLink(ctx, "t-"+name, now, handoff, "", platformstore.Review{})
				} else {
					_, err = st.VerifyByCode(ctx, platformstore.CodeAttempt{
						Email: name + "@x.io", Now: now, AttemptKey: fmt.Sprintf("%x", sha256.Sum256([]byte(name))),
						Policy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 10, BlockFor: time.Hour},
						Match:  func(_ int64, stored string) bool { return stored == "c-"+name },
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

// Provider invite acceptance claims a pending account and removes its pending team. Confirmation
// locks that team before the account; acceptance must do the same, or the two transactions form the
// team↔account deadlock that this schedule used to trigger.
func TestConfirmRacesProviderInviteAcceptance(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "confirmprovider", now)
	email := "confirmprovider@x.io"
	if _, err := st.UpsertInvite(ctx, platformstore.InviteParams{
		TeamID: 2, Email: email, Role: "member", Permissions: []byte(`[]`), TokenHash: hex64('i'),
		ExpiresAt: now.Add(time.Hour), Actor: platformstore.Actor{UserID: 101}, Now: now, MaxPerHour: 10,
		Letter: platformstore.Letter{To: email, Template: "invite"},
	}); err != nil {
		t.Fatal(err)
	}

	locked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	undo := st.SetVerifyTeamLockedHook(func(teamID int64) {
		if teamID == su.TeamID {
			once.Do(func() { close(locked) })
			<-release
		}
	})
	defer undo()

	confirmed := make(chan error, 1)
	go func() {
		_, err := st.VerifyByLink(ctx, "t-confirmprovider", now,
			platformstore.NewToken{Purpose: "handoff", CodeHash: hsChallenge, TokenHash: hex64('h'), ExpiresAt: now.Add(time.Hour)},
			"", platformstore.Review{})
		confirmed <- err
	}()
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("confirmation never locked its pending team")
	}

	accepted := make(chan error, 1)
	go func() {
		_, err := st.AcceptInvite(ctx, platformstore.AcceptParams{
			TokenHash: hex64('i'), Now: now,
			Provider:      ptrProvider(google("confirm-provider", email, true, true)),
			ProviderEmail: email,
			UnusableHash:  func() (string, error) { return "!unusable", nil },
			Handoff:       platformstore.NewToken{CodeHash: hsChallenge, TokenHash: hex64('s'), ExpiresAt: now.Add(time.Hour)},
		})
		accepted <- err
	}()
	select {
	case err := <-accepted:
		t.Fatalf("provider acceptance passed the held pending team: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	close(release)

	for name, ch := range map[string]<-chan error{"confirm": confirmed, "provider accept": accepted} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s hung", name)
		}
	}
}

func ptrProvider(in platformstore.ProviderSignIn) *platformstore.ProviderSignIn { return &in }

func TestVerifyByCodeNeverDropsPinnedTeam(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	su := signUpPending(t, st, "movingcode", now)
	r, err := st.DB().Exec(`INSERT INTO team (slug, name, status, pending_expires_at, created_by, created_at)
VALUES ('movingcode-alt', 'Moving alt', 'pending', ?, ?, ?)`, now.Add(time.Hour), su.UserID, now)
	if err != nil {
		t.Fatal(err)
	}
	altID, err := r.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	attempt := 0
	undo := st.SetVerifyCodePinnedHook(func(pinned int64) {
		attempt++
		target := altID
		if pinned == altID {
			target = su.TeamID
		}
		if _, err := st.DB().Exec(`INSERT INTO email_token
(user_id, team_id, purpose, token_hash, code_hash, expires_at) VALUES (?, ?, 'verify', ?, ?, ?)`,
			su.UserID, target, fmt.Sprintf("moving-%d", attempt), "c-movingcode", now.Add(time.Hour)); err != nil {
			t.Errorf("insert moving verify letter: %v", err)
		}
	})
	defer undo()

	_, err = st.VerifyByCode(ctx, platformstore.CodeAttempt{
		Email: "movingcode@x.io", Now: now, AttemptKey: fmt.Sprintf("%x", sha256.Sum256([]byte("movingcode"))),
		Policy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 10, BlockFor: time.Hour},
		Match:  func(_ int64, stored string) bool { return stored == "c-movingcode" },
	}, platformstore.NewToken{Purpose: "handoff", CodeHash: hsChallenge, TokenHash: "moving-handoff", ExpiresAt: now.Add(time.Hour)},
		"", platformstore.Review{})
	if !errors.Is(err, platformstore.ErrTryAgain) {
		t.Fatalf("moving code confirmation = %v, want ErrTryAgain", err)
	}
	if attempt != 3 {
		t.Fatalf("pin attempts = %d, want 3", attempt)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM platform_user WHERE id = ? AND status = 'pending'`, su.UserID); n != 1 {
		t.Fatalf("pending account changed: %d", n)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE id IN (?, ?) AND status = 'pending'`, su.TeamID, altID); n != 2 {
		t.Fatalf("pending teams changed: %d", n)
	}
}
