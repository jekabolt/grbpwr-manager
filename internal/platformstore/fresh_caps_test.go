package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// behindAccountLock runs call while another transaction holds the account FOR UPDATE; once call
// waits for that lock, during writes inside the holder, which commits. Answers call's error.
func behindAccountLock(t *testing.T, st *platformstore.Store, userID int64, during func(tx *sqlx.Tx), call func() error) error {
	t.Helper()
	tx, err := st.DB().Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	if err := tx.Get(&id, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, userID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	deadline := time.Now().Add(10 * time.Second)
	for countRows(t, st, `SELECT COUNT(*) FROM performance_schema.data_locks
WHERE OBJECT_SCHEMA = DATABASE() AND OBJECT_NAME = 'platform_user' AND LOCK_STATUS = 'WAITING'`) == 0 {
		select {
		case err := <-done:
			t.Fatalf("the call did not wait for the account: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the call never waited for the account")
		}
		time.Sleep(20 * time.Millisecond)
	}
	during(tx)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not finish after the lock")
		return nil
	}
}

func insertPasswordAudits(t *testing.T, tx *sqlx.Tx, teamID, target int64, action string, n int, at time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := tx.Exec(`INSERT INTO platform_audit (actor_user_id, team_id, action, detail, ip, created_at)
VALUES (NULL, ?, ?, JSON_OBJECT('target_user', CAST(? AS CHAR)), '203.0.113.9', ?)`, teamID, action, target, at); err != nil {
			t.Fatal(err)
		}
	}
}

// Requests at once on one person each wait for the account's lock and count their caps after it:
// what the request ahead committed while they waited counts. The owner check and the team #1 lookup
// read before the lock; at REPEATABLE READ that read fixed the snapshot and every count after the
// lock missed the rows the lock waited for.
func TestCapsCountWhatTheLockWaitedFor(t *testing.T) {
	ctx := context.Background()

	t.Run("owner reset letter", func(t *testing.T) {
		st := openFresh(t)
		now, _ := seedSetTeam(t, st)
		at := now.Add(time.Minute)
		err := behindAccountLock(t, st, 104, func(tx *sqlx.Tx) {
			if _, err := tx.Exec(`INSERT INTO platform_email (to_email, template, payload, status, created_at)
VALUES ('new@x.io', 'reset', '{}', 'pending', ?)`, at); err != nil {
				t.Fatal(err)
			}
		}, func() error {
			_, err := st.SendMemberReset(ctx, platformstore.MemberPasswordParams{TeamID: 5, UserID: 104,
				Actor: platformstore.Actor{UserID: 106}, Now: at, MaxPerHour: 1, IP: "203.0.113.9", Letter: resetLetter('r', at)})
			return err
		})
		if !errors.Is(err, platformstore.ErrLetterCap) {
			t.Fatalf("owner reset after a letter committed behind the lock = %v, want ErrLetterCap", err)
		}
	})

	t.Run("owner set", func(t *testing.T) {
		st := openFresh(t)
		now, _ := seedSetTeam(t, st)
		at := now.Add(time.Minute)
		err := behindAccountLock(t, st, 104, func(tx *sqlx.Tx) {
			insertPasswordAudits(t, tx, 5, 104, "member_password_set", platformstore.MemberPasswordPairCap, at)
		}, func() error {
			_, err := setByAlfa(st, 106, tpw(1), at)
			return err
		})
		if !errors.Is(err, platformstore.ErrMemberPasswordCap) {
			t.Fatalf("owner set after the team's cap filled behind the lock = %v, want ErrMemberPasswordCap", err)
		}
	})

	t.Run("team #1 admin reset", func(t *testing.T) {
		st := openFresh(t)
		ids := seedTeamOneChange(t, st)
		at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		err := behindAccountLock(t, st, ids["plain"], func(tx *sqlx.Tx) {
			insertPasswordAudits(t, tx, 1, ids["plain"], "member_password_set", platformstore.MemberPasswordPairCap, at)
		}, func() error {
			_, err := st.ResetTeamOneByHandle(ctx, "plain", tpw(1),
				platformstore.TeamOneSet{ActorHandle: "boss", IP: "203.0.113.7", Via: "accounts_reset", Base: "beta.example"}, at)
			return err
		})
		if !errors.Is(err, platformstore.ErrMemberPasswordCap) {
			t.Fatalf("team #1 reset after the cap filled behind the lock = %v, want ErrMemberPasswordCap", err)
		}
	})

	t.Run("master password", func(t *testing.T) {
		st := openFresh(t)
		ids := seedTeamOneChange(t, st)
		at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		err := behindAccountLock(t, st, ids["plain"], func(tx *sqlx.Tx) {
			insertPasswordAudits(t, tx, 1, ids["plain"], "member_password_set", platformstore.MemberPasswordPairCap, at)
		}, func() error {
			_, err := st.SetPasswordAndRevokeSessions(ctx, masterChange("plain", tpw(2), at))
			return err
		})
		if !errors.Is(err, platformstore.ErrMemberPasswordCap) {
			t.Fatalf("master write after the cap filled behind the lock = %v, want ErrMemberPasswordCap", err)
		}
	})
}
