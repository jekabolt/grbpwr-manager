package platformstore_test

import (
	"context"
	"strings"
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
	st.Close()
	st, err = platformstore.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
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
