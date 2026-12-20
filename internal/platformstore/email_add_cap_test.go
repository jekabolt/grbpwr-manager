package platformstore_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// TestEmailAddCapAcrossAccounts: accounts without email that all ask for one address at once queue
// letters to it up to the hourly cap and no further (Codex #182 no. 3: each counted, then inserted,
// under its own account's lock only).
func TestEmailAddCapAcrossAccounts(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	const accounts, limit = 12, 3
	for i := range accounts {
		s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (?, NULL, ?, 'h', 'active')`,
			700+i, fmt.Sprintf("cap-%d", i))
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		sent  int
		start = make(chan struct{})
	)
	for i := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := st.RequestEmailAdd(ctx, platformstore.EmailAddRequest{
				UserID: int64(700 + i), Email: "delivered+cap@resend.dev", Now: now, MaxPerHour: limit,
				Chain: fmt.Sprintf("capchain%024d", i), Verify: func(string, bool) error { return nil },
				Letter: func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
					return platformstore.NewToken{TokenHash: fmt.Sprintf("%064x", i+1), CodeHash: fmt.Sprintf("%064x", 100+i),
						ExpiresAt: now.Add(time.Hour)}, platformstore.Letter{Code: "604217"}, nil
				},
			})
			if err != nil {
				t.Errorf("account %d: %v", i, err)
				return
			}
			if ok {
				mu.Lock()
				sent++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	letters := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = 'delivered+cap@resend.dev' AND template = 'email_add'`)
	if sent != limit || letters != limit {
		t.Fatalf("sent %d, letters %d, want %d", sent, letters, limit)
	}
}
