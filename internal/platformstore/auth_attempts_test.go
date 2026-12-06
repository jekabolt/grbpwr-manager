package platformstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

func TestAuthAttemptsPersistAcrossStoreRestartAndCleanUp(t *testing.T) {
	ctx := context.Background()
	d := freshDSN(t)
	st, err := platformstore.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	policy := platformstore.AuthAttemptPolicy{Window: time.Minute, MaxFailures: 10, BlockFor: time.Minute}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	key := strings.Repeat("a", 64)
	for i := 1; i <= 10; i++ {
		blocked, err := st.RecordAuthFailure(ctx, key, now.Add(time.Duration(i)*time.Second), policy)
		if err != nil || blocked != (i == 10) {
			t.Fatalf("failure %d: blocked=%v err=%v", i, blocked, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = platformstore.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if blocked, err := st.AuthAttemptBlocked(ctx, key, now.Add(11*time.Second), policy); err != nil || !blocked {
		t.Fatalf("block after restart = %v, %v", blocked, err)
	}
	other := strings.Repeat("b", 64)
	if blocked, err := st.AuthAttemptBlocked(ctx, other, now.Add(11*time.Second), policy); err != nil || blocked {
		t.Fatalf("independent key = %v, %v", blocked, err)
	}

	old := strings.Repeat("c", 64)
	if _, err := st.RecordAuthFailure(ctx, old, now, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE auth_attempt SET updated_at = ? WHERE attempt_key = ?`, now.Add(-49*time.Hour), old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAuthFailure(ctx, other, now.Add(12*time.Second), policy); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := st.DB().GetContext(ctx, &rows, `SELECT COUNT(*) FROM auth_attempt WHERE attempt_key = ?`, old); err != nil || rows != 0 {
		t.Fatalf("stale attempt rows = %d, %v", rows, err)
	}
}

func TestReserveAuthAttemptSerializesParallelGuesses(t *testing.T) {
	ctx := context.Background()
	st := openFresh(t)
	policy := platformstore.AuthAttemptPolicy{Window: time.Minute, MaxFailures: 10, BlockFor: time.Minute}
	now := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	key := strings.Repeat("d", 64)
	const guesses = 40
	start := make(chan struct{})
	errs := make(chan error, guesses)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range guesses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := st.ReserveAuthAttempt(ctx, key, now, policy)
			if err != nil {
				errs <- err
				return
			}
			if ok {
				admitted.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := admitted.Load(); got != int32(policy.MaxFailures) {
		t.Fatalf("parallel password checks admitted = %d, want %d", got, policy.MaxFailures)
	}
	var count int
	if err := st.DB().GetContext(ctx, &count, `SELECT attempt_count FROM auth_attempt WHERE attempt_key = ?`, key); err != nil || count != policy.MaxFailures {
		t.Fatalf("reserved count = %d, %v", count, err)
	}
	if ok, err := st.ReserveAuthAttempt(ctx, key, now.Add(time.Second), policy); err != nil || ok {
		t.Fatalf("guess after threshold allowed=%v err=%v", ok, err)
	}
	if err := st.ClearAuthAttempt(ctx, key); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ReserveAuthAttempt(ctx, key, now.Add(2*time.Second), policy); err != nil || !ok {
		t.Fatalf("first guess after credential success allowed=%v err=%v", ok, err)
	}
}

func TestCodeFailureCleansStaleAuthAttempts(t *testing.T) {
	ctx := context.Background()
	st := openFresh(t)
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	oldKey := strings.Repeat("e", 64)
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO auth_attempt
(attempt_key, window_started_at, attempt_count, blocked_until, updated_at) VALUES (?, ?, 1, NULL, ?)`,
		oldKey, now.Add(-49*time.Hour), now.Add(-49*time.Hour)); err != nil {
		t.Fatal(err)
	}
	a := platformstore.CodeAttempt{
		Email: "missing@example.test", Now: now, AttemptKey: strings.Repeat("f", 64),
		Policy: platformstore.AuthAttemptPolicy{Window: time.Hour, MaxFailures: 10, BlockFor: time.Hour},
		Match:  func(int64, string) bool { return false },
	}
	if _, err := st.VerifyByCode(ctx, a, platformstore.NewToken{}, "", platformstore.Review{}); !errors.Is(err, platformstore.ErrTokenInvalid) {
		t.Fatalf("wrong code = %v, want ErrTokenInvalid", err)
	}
	if rows := countRows(t, st, `SELECT COUNT(*) FROM auth_attempt WHERE attempt_key = ?`, oldKey); rows != 0 {
		t.Fatalf("stale auth-attempt rows after code failure = %d", rows)
	}
}
