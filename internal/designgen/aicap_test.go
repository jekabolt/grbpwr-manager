package designgen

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

// teams-guard lane 3 — the team's monthly AI cap on the design worker.

func capAt(usd string) aiprov.SpendCapFunc {
	return func(context.Context) (decimal.Decimal, bool, error) {
		return decimal.RequireFromString(usd), true, nil
	}
}

// spentThisMonth seeds a priced call of today in the ledger the worker books to.
func spentThisMonth(ai *aiprovtest.Store, usd string) {
	now := time.Now().UTC()
	ai.Seed(aiprovtest.Row{
		Start: entity.AICallStart{OccurredAt: now, DayLocal: entity.BudgetDayKey(now, entity.DefaultBudgetTimezone),
			ProviderKey: entity.AIProviderOpenRouter, Purpose: entity.AIPurposeImageGenerate, Actor: "im"},
		Status: entity.AICallOK,
		End:    entity.AICallEnd{Status: entity.AICallOK, CostUSD: decimal.NewNullDecimal(decimal.RequireFromString(usd))},
	})
}

// capLedger books the worker into a ledger holding spentUSD this month under a capUSD cap, the
// worker's pre-flight asking the same cap (app.go's wiring).
func capLedger(w *Worker, spentUSD, capUSD string) *aiprovtest.Store {
	ai := &aiprovtest.Store{}
	spentThisMonth(ai, spentUSD)
	l := aiprov.NewLedger(ai, func() string { return entity.DefaultBudgetTimezone })
	l.SetSpendCap(capAt(capUSD))
	w.ledger = l
	w.SetAICapGate(l.CheckCap)
	return ai
}

func cappedJob(ledger *aiprov.Ledger) Job {
	return Job{RunID: 9, Kind: entity.DesignRunKindFlat, Prompt: "a flat", Layout: "one",
		Recorder: runRecorder{ledger: ledger, runID: 9, attemptNo: 1,
			purpose: entity.AIPurposeImageGenerate, actor: "im"}}
}

// TestAnImageCallOfATeamAtItsCapNeverLeaves — $20 of $20 spent: the image route returns the cap's
// refusal and the provider stand receives NOTHING; no ledger row is added; the attempt reads
// failed · ai_cap_reached, terminal (no money moved, a retry would meet the same cap).
// MUTATION (measured): runRecorder.Begin opening with r.ledger.Begin (no gate) → the stand is hit, red.
func TestAnImageCallOfATeamAtItsCapNeverLeaves(t *testing.T) {
	stand := newImageStand(t, 0.04)
	ai := &aiprovtest.Store{}
	spentThisMonth(ai, "20")
	l := aiprov.NewLedger(ai, func() string { return entity.DefaultBudgetTimezone })
	l.SetSpendCap(capAt("20"))

	_, err := imageRoute(stand.srv.URL).Execute(context.Background(), cappedJob(l))
	require.ErrorIs(t, err, aiprov.ErrSpendCapReached)
	require.Zero(t, stand.calls.Load(), "the provider is never called")
	require.Len(t, ai.Rows(), 1, "only the seeded row")
	v := classify(err)
	require.False(t, v.Retryable)
	require.Equal(t, CodeAICapReached, v.Code)
	require.Equal(t, entity.DesignAttemptFailed, v.State)
}

// TestAnImageCallFailsClosedWhenItsRowCannotBeWritten — a capped team, the ledger INSERT fails: the
// call is refused (ErrSpendUnrecorded), the stand receives nothing, the verdict is retryable weather.
func TestAnImageCallFailsClosedWhenItsRowCannotBeWritten(t *testing.T) {
	stand := newImageStand(t, 0.04)
	ai := &aiprovtest.Store{BeginErr: errors.New("deadlock")}
	l := aiprov.NewLedger(ai, func() string { return entity.DefaultBudgetTimezone })
	l.SetSpendCap(capAt("20"))

	_, err := imageRoute(stand.srv.URL).Execute(context.Background(), cappedJob(l))
	require.ErrorIs(t, err, aiprov.ErrSpendUnrecorded)
	require.Zero(t, stand.calls.Load())
	v := classify(err)
	require.True(t, v.Retryable)
	require.Equal(t, CodeAISpendUnrecorded, v.Code)
	require.Equal(t, entity.DesignAttemptFailed, v.State)
}

// TestAFreshRunOfATeamAtItsCapOpensNoAttempt — the worker's pre-flight asks the cap (SetAICapGate)
// before any attempt row: the run fails ai_cap_reached, not retryable, no StartAttempt, the stand
// is never called. Under the cap the same run pays as before.
// MUTATION (measured): the aiCapCheck pre-flight removed from dispatch → an attempt is started and
// the refusal comes from the route instead (started non-empty) → red.
func TestAFreshRunOfATeamAtItsCapOpensNoAttempt(t *testing.T) {
	stand := newImageStand(t, 0.04)
	st := &fakeStore{}
	w := testWorker(st, nil, newFakeSink(ContentTypePNG), Providers{Image: imageRoute(stand.srv.URL)})
	capLedger(w, "20", "20")

	require.NoError(t, w.execute(context.Background(), perViewFlat(51), "tok"))
	require.Empty(t, st.started, "no attempt row: nothing was bought")
	require.Zero(t, stand.calls.Load())
	require.Len(t, st.failed, 1)
	require.Equal(t, CodeAICapReached, st.failed[0].ErrorCode)
	require.False(t, st.failed[0].Retryable)

	// Under the cap: the same run pays.
	st2 := &fakeStore{}
	w2 := testWorker(st2, nil, newFakeSink(ContentTypePNG), Providers{Image: imageRoute(stand.srv.URL)})
	capLedger(w2, "5", "20")
	require.NoError(t, w2.execute(context.Background(), perViewFlat(52), "tok"))
	require.Len(t, st2.started, 1)
	require.EqualValues(t, 2, stand.calls.Load(), "per_view × 2 views")
}

func TestAICapGateIsOptional(t *testing.T) {
	w := &Worker{}
	require.NoError(t, w.aiCapCheck(context.Background()))
	w.SetAICapGate(func(context.Context) error { return nil })
	require.NoError(t, w.aiCapCheck(context.Background()))
}
