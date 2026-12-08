package admin

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/aiprov"
	"github.com/jekabolt/grbpwr-manager/internal/aiprov/aiprovtest"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// teams-guard lane 3 — the team's monthly AI cap at the admin API.

// capped dresses the ledger with a $capUSD cap over $spentUSD already booked this month.
func capped(spentUSD, capUSD string) func(*aiprov.Ledger, *teamLedgerStore) {
	return func(l *aiprov.Ledger, st *teamLedgerStore) {
		now := time.Now().UTC()
		st.Seed(aiprovtest.Row{
			Start: entity.AICallStart{OccurredAt: now, DayLocal: entity.BudgetDayKey(now, "Europe/Warsaw"),
				ProviderKey: entity.AIProviderOpenRouter, Purpose: entity.AIPurposeEmailTranslate, Actor: "anna"},
			Status: entity.AICallOK,
			End:    entity.AICallEnd{Status: entity.AICallOK, CostUSD: decimal.NewNullDecimal(decimal.RequireFromString(spentUSD))},
		})
		l.SetSpendCap(func(context.Context) (decimal.Decimal, bool, error) {
			return decimal.RequireFromString(capUSD), true, nil
		})
	}
}

// TestTranslateFieldsOfATeamAtItsCapIsRefused — $20 of $20: RESOURCE_EXHAUSTED with the short
// message, the provider is never called, no row is added. Under the cap the same press goes.
// MUTATION (measured): aiUncalledRefusal without its AICapStatus line → the refusal is Internal → red.
func TestTranslateFieldsOfATeamAtItsCapIsRefused(t *testing.T) {
	client, calls := newTranslateOpenRouter(t, `{"translations":{"fr":{"name":"x"},"de":{"name":"y"}}}`)
	ai, store := newLedgeredRouterWith(t, client, capped("20", "20"))
	s := &Server{ai: ai, enhanceSem: make(chan struct{}, maxConcurrentEnhance)}

	_, err := s.TranslateFields(teamTwo(), translateReq())
	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	require.Equal(t, AICapRefusal, status.Convert(err).Message())
	require.Empty(t, *calls, "the provider is never called")
	require.Len(t, store.Rows(), 1, "only the seeded row")

	client2, calls2 := newTranslateOpenRouter(t, `{"translations":{"fr":{"name":"x"},"de":{"name":"y"}}}`)
	ai2, store2 := newLedgeredRouterWith(t, client2, capped("19.99", "20"))
	s2 := &Server{ai: ai2, enhanceSem: make(chan struct{}, maxConcurrentEnhance)}
	_, err = s2.TranslateFields(teamTwo(), translateReq())
	require.NoError(t, err)
	require.Len(t, *calls2, 1)
	require.Len(t, store2.Rows(), 2)
}

// TestTranslateFieldsFailsClosedWhenItsRowCannotBeWritten — a capped team, the ledger INSERT fails:
// UNAVAILABLE, nothing called.
func TestTranslateFieldsFailsClosedWhenItsRowCannotBeWritten(t *testing.T) {
	client, calls := newTranslateOpenRouter(t, `{"translations":{"fr":{"name":"x"},"de":{"name":"y"}}}`)
	ai, _ := newLedgeredRouterWith(t, client, func(l *aiprov.Ledger, st *teamLedgerStore) {
		capped("0", "20")(l, st)
		st.BeginErr = errors.New("deadlock")
	})
	s := &Server{ai: ai, enhanceSem: make(chan struct{}, maxConcurrentEnhance)}
	_, err := s.TranslateFields(teamTwo(), translateReq())
	require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	require.Equal(t, AISpendUnrecordedRefusal, status.Convert(err).Message())
	require.Empty(t, *calls)
}

func TestAICapStatus(t *testing.T) {
	require.Nil(t, AICapStatus(nil))
	require.Nil(t, AICapStatus(errors.New("boom")))
	st := AICapStatus(fmt.Errorf("design: %w", &aiprov.SpendCapError{CapUSD: decimal.NewFromInt(20), SpentUSD: decimal.NewFromInt(21)}))
	require.Equal(t, codes.ResourceExhausted, status.Code(st))
	require.Equal(t, AICapRefusal, status.Convert(st).Message())
	// a flattened chain still maps (the token in the text)
	st = AICapStatus(errors.New("rpc: " + aiprov.ErrSpendUnrecorded.Error()))
	require.Equal(t, codes.Unavailable, status.Code(st))
}

func TestAICapDoor(t *testing.T) {
	s := &Server{}
	require.NoError(t, s.aiCapDoor(context.Background()), "no check")
	s.SetAICapCheck(func(context.Context) error { return nil })
	require.NoError(t, s.aiCapDoor(context.Background()))
	s.SetAICapCheck(func(context.Context) error { return aiprov.ErrSpendCapReached })
	require.Equal(t, codes.ResourceExhausted, status.Code(s.aiCapDoor(context.Background())))
	s.SetAICapCheck(func(context.Context) error { return errors.New("odd") })
	require.Equal(t, codes.Unavailable, status.Code(s.aiCapDoor(context.Background())), "an unknown failure fails closed")
}
