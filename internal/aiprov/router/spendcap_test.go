package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/aiprovtest"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// teams-guard lane 3 — the router asks the team's cap before every physical call (ledger.Open).

func capUSD(usd string) aiprov.SpendCapFunc {
	return func(context.Context) (decimal.Decimal, bool, error) {
		return decimal.RequireFromString(usd), true, nil
	}
}

// spentToday seeds a priced call of today (the router rig's ledger runs on the real clock).
func spentToday(rg *rig, usd string) {
	now := time.Now().UTC()
	rg.store.Seed(aiprovtest.Row{
		Start: entity.AICallStart{OccurredAt: now, DayLocal: entity.BudgetDayKey(now, entity.DefaultBudgetTimezone),
			ProviderKey: entity.AIProviderOpenRouter, Purpose: entity.AIPurposeTechCardEnhance, Actor: "im"},
		Status: entity.AICallOK,
		End:    entity.AICallEnd{Status: entity.AICallOK, CostUSD: decimal.NewNullDecimal(decimal.RequireFromString(usd))},
	})
}

// TestChatOfATeamAtItsCapCallsNobody — $20 spent against a $20 cap: Chat answers ErrSpendCapReached,
// NO transport is entered (not even the fallback: a refusal is not a provider's failure) and no row
// is added. The cap lifted, the same purpose calls again — the refusal left no breaker reservation.
// MUTATION (measured): call() opening the row with r.ledger.Begin (fail-open, no gate) → red.
func TestChatOfATeamAtItsCapCallsNobody(t *testing.T) {
	rg := newRig(t, fallbackRoute(entity.AIPurposeTechCardEnhance), testDefaults, 0)
	spentToday(rg, "20")
	rg.ledger.SetSpendCap(capUSD("20"))
	before := len(rg.rows())

	_, err := rg.router.Chat(context.Background(), entity.AIPurposeTechCardEnhance, chatReq)
	require.ErrorIs(t, err, aiprov.ErrSpendCapReached)
	require.Zero(t, rg.or.n(), "the primary is never called")
	require.Zero(t, rg.oa.n(), "nor the fallback")
	require.Len(t, rg.rows(), before)

	rg.ledger.SetSpendCap(capUSD("100"))
	res, err := rg.router.Chat(context.Background(), entity.AIPurposeTechCardEnhance, chatReq)
	require.NoError(t, err)
	require.Equal(t, "ok", res.Text)
	require.Equal(t, 1, rg.or.n())
}

// TestChatFailsClosedWhenACappedTeamsRowCannotBeWritten — the ledger INSERT fails for a capped team:
// Chat answers ErrSpendUnrecorded and the transport is never entered (the call would be invisible to
// the cap). The same failure for an uncapped team still calls (the owner's rule: observer, not gate).
func TestChatFailsClosedWhenACappedTeamsRowCannotBeWritten(t *testing.T) {
	rg := newRig(t, nil, testDefaults, 0)
	rg.store.BeginErr = errors.New("deadlock")
	rg.ledger.SetSpendCap(capUSD("20"))

	_, err := rg.router.Chat(context.Background(), entity.AIPurposeTechCardEnhance, chatReq)
	require.ErrorIs(t, err, aiprov.ErrSpendUnrecorded)
	require.Zero(t, rg.or.n())

	rg.ledger.SetSpendCap(nil)
	_, err = rg.router.Chat(context.Background(), entity.AIPurposeTechCardEnhance, chatReq)
	require.NoError(t, err)
	require.Equal(t, 1, rg.or.n(), "an uncapped team's call is not stopped by bookkeeping")
}
