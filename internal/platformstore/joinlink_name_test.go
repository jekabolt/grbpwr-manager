package platformstore_test

import (
	"context"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// D7.2: a request on the people screen carries the name the person gave their account, so the
// owner reads who asks and not only an address. Both lists serve the screen; both carry it, and a
// name written after the request shows too (it is read from the account, not copied at request time).
func TestJoinRequestCarriesTheRequesterName(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	_, stranger, now, _, token := seedJoinLink(t, st)
	if res, err := st.JoinTeam(ctx, platformstore.JoinDecisionParams{TeamID: 2, UserID: stranger, Token: token, Pepper: joinPepper, Now: now}); err != nil || res.State != platformstore.JoinPending {
		t.Fatalf("request = %+v, %v", res, err)
	}
	lists := map[string]func() ([]platformstore.PendingJoinRequest, error){
		"pending":      func() ([]platformstore.PendingJoinRequest, error) { return st.PendingJoinRequests(ctx, 2, now) },
		"for approval": func() ([]platformstore.PendingJoinRequest, error) { return st.JoinRequestsForApproval(ctx, 2, now) },
	}
	want := func(first, last, shown string) {
		t.Helper()
		for name, list := range lists {
			rows, err := list()
			if err != nil || len(rows) != 1 {
				t.Fatalf("%s = %+v, %v", name, rows, err)
			}
			if rows[0].FirstName != first || rows[0].LastName != last {
				t.Fatalf("%s: name = %q %q, want %q %q", name, rows[0].FirstName, rows[0].LastName, first, last)
			}
			if got := platformstore.DisplayName(rows[0].FirstName, rows[0].LastName); got != shown {
				t.Fatalf("%s: shown = %q, want %q", name, got, shown)
			}
		}
	}
	want("", "", "") // no profile yet: the line stays the address alone
	if _, err := st.DB().ExecContext(ctx, `UPDATE platform_user SET first_name = 'Noor', last_name = 'Haddad' WHERE id = ?`, stranger); err != nil {
		t.Fatal(err)
	}
	want("Noor", "Haddad", "Noor Haddad")
	if _, err := st.DB().ExecContext(ctx, `UPDATE platform_user SET first_name = '', last_name = ' Haddad ' WHERE id = ?`, stranger); err != nil {
		t.Fatal(err)
	}
	want("", " Haddad ", "Haddad")
}
