package aiprov

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov/aiprovtest"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// teams-guard lane 3 — the team's monthly AI cap on the ledger (spendcap.go).

var capNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// capOf is a SpendCapFunc answering a fixed cap.
func capOf(usd string) SpendCapFunc {
	return func(context.Context) (decimal.Decimal, bool, error) {
		return decimal.RequireFromString(usd), true, nil
	}
}

func noCap(context.Context) (decimal.Decimal, bool, error) { return decimal.Zero, false, nil }

// pricedRow seeds a finished, priced call of the given day.
func pricedRow(st *aiprovtest.Store, day, usd string) {
	st.Seed(aiprovtest.Row{
		Start: entity.AICallStart{
			OccurredAt: capNow, DayLocal: day, ProviderKey: entity.AIProviderOpenRouter,
			Purpose: entity.AIPurposeTechCardEnhance, Actor: "im",
		},
		Status: entity.AICallOK,
		End:    entity.AICallEnd{Status: entity.AICallOK, CostUSD: decimal.NewNullDecimal(decimal.RequireFromString(usd))},
	})
}

func verbs(st *aiprovtest.Store) []string {
	var out []string
	for _, w := range st.Writes() {
		out = append(out, w.Verb)
	}
	return out
}

func chatStart() entity.AICallStart {
	return entity.AICallStart{ProviderKey: entity.AIProviderOpenRouter, Model: "m",
		Purpose: entity.AIPurposeTechCardEnhance, Actor: "im"}
}

// TestOpenRefusesATeamAtItsCapBeforeAnyRow — $12 + $8 this month against a $20 cap: Open refuses
// with ErrSpendCapReached (the numbers in *SpendCapError) and writes NO row: the call never leaves.
// Last month's $50 is not counted.
// MUTATION (measured): spent.GreaterThanOrEqual(capUSD) → spent.GreaterThan(capUSD) → red (exactly
// at the cap must refuse); dropping the refusal in gate → red.
func TestOpenRefusesATeamAtItsCapBeforeAnyRow(t *testing.T) {
	st := &aiprovtest.Store{}
	pricedRow(st, "2026-11-30", "50")
	pricedRow(st, "2026-12-01", "12")
	pricedRow(st, "2026-12-05", "8")
	l := ledgerAt(st, "UTC", capNow)
	l.SetSpendCap(capOf("20"))
	before := len(st.Rows())

	h, err := l.Open(context.Background(), chatStart())
	require.Nil(t, h)
	require.ErrorIs(t, err, ErrSpendCapReached)
	var ce *SpendCapError
	require.True(t, errors.As(err, &ce))
	require.Equal(t, "20.00", ce.SpentUSD.StringFixed(2))
	require.Equal(t, "20.00", ce.CapUSD.StringFixed(2))
	require.Len(t, st.Rows(), before, "a refused call opens no row")
	require.Equal(t, []string{"spend"}, verbs(st), "the month is read, nothing is written")
	require.True(t, IsSpendCapReached(errors.New("rpc error: "+err.Error())), "the flattened text still matches")

	require.ErrorIs(t, l.CheckCap(context.Background()), ErrSpendCapReached)
}

// TestOpenUnderTheCapOpensTheRow — $12 of $20: the row is opened (the permission) and the handle
// carries its id.
func TestOpenUnderTheCapOpensTheRow(t *testing.T) {
	st := &aiprovtest.Store{}
	pricedRow(st, "2026-12-01", "12")
	l := ledgerAt(st, "UTC", capNow)
	l.SetSpendCap(capOf("20"))

	h, err := l.Open(context.Background(), chatStart())
	require.NoError(t, err)
	require.NotNil(t, h)
	require.NotZero(t, h.ID)
	require.Equal(t, []string{"spend", "begin"}, verbs(st))
	require.NoError(t, l.CheckCap(context.Background()))
}

// TestOpenFailsClosedForACappedTeam — FAIL CLOSED: a capped team's call whose row cannot be written,
// whose month cannot be summed or whose cap cannot be read is refused with ErrSpendUnrecorded and no
// handle — the caller must not call.
// MUTATION (measured): the limited branch of Open returning l.begin(ctx, s), nil (Begin's fail-open)
// → the row-write case red.
func TestOpenFailsClosedForACappedTeam(t *testing.T) {
	t.Run("row unwritable", func(t *testing.T) {
		st := &aiprovtest.Store{BeginErr: errors.New("deadlock")}
		l := ledgerAt(st, "UTC", capNow)
		l.SetSpendCap(capOf("20"))
		h, err := l.Open(context.Background(), chatStart())
		require.Nil(t, h)
		require.ErrorIs(t, err, ErrSpendUnrecorded)
		require.True(t, IsSpendUnrecorded(err))
	})
	t.Run("month unreadable", func(t *testing.T) {
		st := &aiprovtest.Store{SpendErr: errors.New("connection refused")}
		l := ledgerAt(st, "UTC", capNow)
		l.SetSpendCap(capOf("20"))
		h, err := l.Open(context.Background(), chatStart())
		require.Nil(t, h)
		require.ErrorIs(t, err, ErrSpendUnrecorded)
		require.Equal(t, []string{"spend"}, verbs(st), "no row after a failed read")
	})
	t.Run("cap unreadable", func(t *testing.T) {
		st := &aiprovtest.Store{}
		l := ledgerAt(st, "UTC", capNow)
		l.SetSpendCap(func(context.Context) (decimal.Decimal, bool, error) {
			return decimal.Zero, false, errors.New("control plane down")
		})
		h, err := l.Open(context.Background(), chatStart())
		require.Nil(t, h)
		require.ErrorIs(t, err, ErrSpendUnrecorded)
		require.Empty(t, verbs(st))
		require.ErrorIs(t, l.CheckCap(context.Background()), ErrSpendUnrecorded)
	})
}

// TestOpenOfAnUncappedTeamIsBegin — no cap (team #1, a cap of 0, the default off): Open is Begin,
// fail-open as before — a row that cannot be written never stops the owner's call, and the month is
// not even read.
func TestOpenOfAnUncappedTeamIsBegin(t *testing.T) {
	for name, fn := range map[string]SpendCapFunc{"no cap func": nil, "not limited": noCap} {
		t.Run(name, func(t *testing.T) {
			st := &aiprovtest.Store{BeginErr: errors.New("deadlock")}
			pricedRow(st, "2026-12-01", "999")
			l := ledgerAt(st, "UTC", capNow)
			l.SetSpendCap(fn)
			h, err := l.Open(context.Background(), chatStart())
			require.NoError(t, err)
			require.NotNil(t, h, "Begin's handle, without an id")
			require.Zero(t, h.ID)
			require.Equal(t, []string{"begin"}, verbs(st))
			require.NoError(t, l.CheckCap(context.Background()))
		})
	}
}

// TestTheBudgetMonthIsTheOrganisationsMonth — 23:30Z on 30 Nov is already 1 Dec in Warsaw: the
// month summed is December, so November's spend does not count against the new month.
func TestTheBudgetMonthIsTheOrganisationsMonth(t *testing.T) {
	st := &aiprovtest.Store{}
	pricedRow(st, "2026-11-30", "20")
	l := ledgerAt(st, "Europe/Warsaw", time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC))
	l.SetSpendCap(capOf("20"))
	h, err := l.Open(context.Background(), chatStart())
	require.NoError(t, err)
	require.NotNil(t, h)
	require.Equal(t, "2026-12-01", h.Start.DayLocal)
}

func TestMonthStart(t *testing.T) {
	require.Equal(t, "2026-12-01", monthStart("2026-12-31"))
	require.Equal(t, "2026-01-01", monthStart("2026-01-01"))
}
