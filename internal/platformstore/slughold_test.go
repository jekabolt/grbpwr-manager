package platformstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// A departed address is never taken again: after a rename its redirect window ends, but the address
// stays held for a sign-up, a new own team and the address check alike (teams-guard, 06.12).
func TestRetiredSlugHeldAfterRedirect(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	seedConsole(t, st)
	seedCreateTeamSessions(t, st)
	now := time.Now().UTC().Truncate(time.Millisecond)

	if err := st.RenameTeam(ctx, 2, "acme-next", "", now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(platformstore.SlugRedirect + 24*time.Hour)

	if taken, err := st.SlugTaken(ctx, "acme", later); err != nil || !taken {
		t.Errorf("address check after the redirect window: taken=%v err=%v, want held", taken, err)
	}
	if _, err := st.CreateTeam(ctx, newTeam(102, "acme", later)); !errors.Is(err, platformstore.ErrSlugTaken) {
		t.Errorf("own team on a retired address: %v, want ErrSlugTaken", err)
	}
	res, err := st.SignUp(ctx, platformstore.SignUpParams{
		Email: "late@x.io", PasswordHash: "h", TeamName: "Late", Slug: "acme", HandleBase: "late",
		Now: later, PendingTTL: time.Hour, MaxLettersPerHour: 3,
		PasswordMatches: func(string) bool { return false },
		Letter: func(int64, *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
			return platformstore.NewToken{Purpose: "verify", TokenHash: "t-late", CodeHash: "c-late", ExpiresAt: later.Add(time.Hour)},
				platformstore.Letter{Template: "verify"}, nil
		},
		TermsVersion: "2026-11", FirstName: "Late", LastName: "Comer",
	})
	if !errors.Is(err, platformstore.ErrSlugTaken) || res.Created {
		t.Errorf("sign-up on a retired address = %+v, %v, want ErrSlugTaken", res, err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM team WHERE slug = 'acme'`); n != 0 {
		t.Errorf("%d teams took the retired address", n)
	}
	// The renamed team itself cannot take its old address back either (RenameTeam already held it).
	if err := st.RenameTeam(ctx, 2, "acme", "", later); !errors.Is(err, platformstore.ErrSlugTaken) {
		t.Fatalf("rename back onto the retired address: %v", err)
	}
}
