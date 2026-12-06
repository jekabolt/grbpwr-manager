package platformstore_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
)

// teams-guard lane 3: each team's own monthly AI cap (team_ai_cap, migration 0021).
func TestTeamAICap(t *testing.T) {
	st := openFresh(t)
	ctx := context.Background()
	usd := decimal.RequireFromString

	// the migration leaves team #1 with no cap (0)
	one, err := st.AICapFor(ctx, 1)
	if err != nil || !one.Valid || !one.Decimal.IsZero() {
		t.Fatalf("team #1 = %+v, %v", one, err)
	}
	// team 2 has no row: the default (Valid false)
	if got, err := st.AICapFor(ctx, 2); err != nil || got.Valid {
		t.Fatalf("team 2 without a row = %+v, %v", got, err)
	}
	// an operator's cap, cents kept
	if err := st.SetAICap(ctx, 2, usd("7.5")); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AICapFor(ctx, 2); err != nil || !got.Valid || got.Decimal.StringFixed(2) != "7.50" {
		t.Fatalf("team 2 = %+v, %v", got, err)
	}
	// 0 = no cap, stored as 0 (not the default)
	if err := st.SetAICap(ctx, 2, decimal.Zero); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.AICapFor(ctx, 2); !got.Valid || !got.Decimal.IsZero() {
		t.Fatalf("team 2 no cap = %+v", got)
	}
	caps, err := st.AICapsFor(ctx, []int64{1, 2, 3})
	if err != nil || len(caps) != 2 || !caps[1].IsZero() || !caps[2].IsZero() {
		t.Fatalf("caps = %v, %v", caps, err)
	}
	// back on the default
	if err := st.ClearAICap(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.AICapFor(ctx, 2); got.Valid {
		t.Fatalf("team 2 cleared = %+v", got)
	}
	if caps, _ := st.AICapsFor(ctx, []int64{1, 2}); len(caps) != 1 {
		t.Fatalf("a team on the default is absent: %v", caps)
	}
	// refused: a negative cap, one that does not fit, no team
	for _, bad := range []struct {
		team int64
		cap  string
	}{{2, "-1"}, {2, "10000000000"}, {0, "5"}} {
		if err := st.SetAICap(ctx, bad.team, usd(bad.cap)); err == nil {
			t.Fatalf("SetAICap(%d, %s) must be refused", bad.team, bad.cap)
		}
	}
}
