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

// TestOneLetterCapPerAddress (Codex #182 pass 2, no. 5): an address's hourly cap counts every kind of
// letter to it. Invites fill it and an add-email request sends nothing; add-email letters fill it and
// an invite answers ErrLetterCap.
func TestOneLetterCapPerAddress(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	ann, _, _ := seedConsole(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const limit = 3
	h := func(c string) string { return strings.Repeat(c, 64) }
	invite := func(email, hash string) error {
		_, err := st.UpsertInvite(ctx, platformstore.InviteParams{TeamID: 2, Email: email, Role: "member", Permissions: []byte(`[]`),
			TokenHash: hash, ExpiresAt: now.Add(7 * 24 * time.Hour), Actor: platformstore.Actor{UserID: ann}, Now: now, MaxPerHour: limit,
			Letter: platformstore.Letter{To: email, Template: "invite", Link: "https://acme.x/join#token=" + hash, TeamName: "Acme", Slug: "acme", From: "ann"}})
		return err
	}
	s23Exec(t, st, `INSERT INTO platform_user (id, email, handle, password_hash, status) VALUES (790, NULL, 'cap-one', 'h', 'active')`)
	n := 0
	add := func(email string) bool {
		n++
		ok, err := st.RequestEmailAdd(ctx, platformstore.EmailAddRequest{
			UserID: 790, Email: email, Now: now, MaxPerHour: limit,
			Chain: fmt.Sprintf("onecap%026d", n), Verify: func(string, bool) error { return nil },
			Letter: func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
				return platformstore.NewToken{TokenHash: fmt.Sprintf("%064x", 900+n), CodeHash: fmt.Sprintf("%064x", 950+n),
					ExpiresAt: now.Add(time.Hour)}, platformstore.Letter{Code: "604217"}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// Invites first: three re-invites of one address fill its hour, the add-email letter does not go.
	for i, c := range []string{"a", "b", "c"} {
		if err := invite("delivered+onecap-a@resend.dev", h(c)); err != nil {
			t.Fatalf("invite %d: %v", i, err)
		}
	}
	if add("delivered+onecap-a@resend.dev") {
		t.Fatal("an add-email letter went past the address's invites")
	}
	// Add-email letters first: they fill the hour, and the invite is refused.
	for i := range limit {
		if !add("delivered+onecap-b@resend.dev") {
			t.Fatalf("add-email letter %d refused under the cap", i)
		}
	}
	if err := invite("delivered+onecap-b@resend.dev", h("d")); !errors.Is(err, platformstore.ErrLetterCap) {
		t.Fatalf("invite after the add-email letters = %v, want ErrLetterCap", err)
	}
	for to, want := range map[string]int{"delivered+onecap-a@resend.dev": limit, "delivered+onecap-b@resend.dev": limit} {
		if got := countRows(t, st, `SELECT COUNT(*) FROM platform_email WHERE to_email = '`+to+`'`); got != want {
			t.Fatalf("%s: %d letters, want %d", to, got, want)
		}
	}
}
