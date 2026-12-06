package aiprov

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// ═══ THE TEAM'S MONTHLY AI CAP (teams-guard lane 3) ═══
//
// A team that is not the owner's must not be able to spend our provider keys without bound. Every
// paid call of a GATED team goes through Ledger.Open, which in this order:
//  1. asks the cap (SpendCapFunc) of the team in ctx — no cap (team #1, a cap of 0, the env switched
//     off) means the call is not gated and Open is exactly Begin, fail-open as before;
//  2. reads what the team's ledger already holds for this budget month (SpendSince, priced rows);
//  3. refuses with ErrSpendCapReached when that is at or above the cap;
//  4. opens the call's row.
//
// FAIL CLOSED. For a gated team the row IS the permission: a cap that cannot be read, a month that
// cannot be summed or a row that cannot be inserted refuses the call (ErrSpendUnrecorded) and the
// request never leaves — an unrecorded call is spend the cap cannot see. Team #1 without a cap keeps
// the ledger's old rule (an observer, never a gate): the owner's work does not stop on bookkeeping.
//
// THE CAP IS SOFT BY THE PRICE OF ONE CALL. A call's price is known only after it answers, so the
// last call under the cap may cross it, and calls running at the same moment all see the sum before
// any of them; rows still dispatching or unpriced (NULL cost) are not in the sum either. The overshoot
// is bounded by the calls in flight; the next call after it is refused.

// The texts carry a token ([ai_cap_reached] / [ai_spend_unrecorded]) no other error is likely to
// contain: IsSpendCapReached / IsSpendUnrecorded fall back to it for handlers that flatten the chain
// (%v, a gRPC status message) — bucket.ErrStorageFull's rule.
var (
	// ErrSpendCapReached — the team's priced spend this month is at or above its cap; nothing was
	// called. Use errors.As(*SpendCapError) for the numbers.
	ErrSpendCapReached = errors.New("ai: the team's monthly AI spend cap is reached [ai_cap_reached]")
	// ErrSpendUnrecorded — a gated call's cap, month or row could not be read or written; nothing
	// was called (fail closed).
	ErrSpendUnrecorded = errors.New("ai: the call's spend could not be recorded, so it was not made [ai_spend_unrecorded]")
)

// IsSpendCapReached: errors.Is first, the sentinel's full text as the fallback.
func IsSpendCapReached(err error) bool { return isSentinel(err, ErrSpendCapReached) }

// IsSpendUnrecorded: errors.Is first, the sentinel's full text as the fallback.
func IsSpendUnrecorded(err error) bool { return isSentinel(err, ErrSpendUnrecorded) }

func isSentinel(err, sentinel error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sentinel) || strings.Contains(err.Error(), sentinel.Error())
}

// SpendCapError carries the numbers of a refusal; it unwraps to ErrSpendCapReached.
type SpendCapError struct {
	CapUSD   decimal.Decimal
	SpentUSD decimal.Decimal
}

func (e *SpendCapError) Error() string {
	return fmt.Sprintf("%s ($%s of $%s)", ErrSpendCapReached.Error(),
		e.SpentUSD.StringFixed(2), e.CapUSD.StringFixed(2))
}

func (e *SpendCapError) Unwrap() error { return ErrSpendCapReached }

// SpendCapFunc answers the monthly cap of the team in ctx. limited=false: the team has no cap and its
// calls are not gated. An error means the cap could not be read; the call is refused (fail closed) —
// the implementation decides which teams may not fail that way (the owner's).
type SpendCapFunc func(ctx context.Context) (capUSD decimal.Decimal, limited bool, err error)

// spendReader is the one ledger read the gate needs (dependency.AI has it; a hand-made store without
// it cannot gate, and a gated call through it fails closed).
type spendReader interface {
	SpendSince(ctx context.Context, fromDay string) (decimal.Decimal, error)
}

// SetSpendCap hangs the team cap on the ledger. nil = no gate (every call is Begin). Call before use.
func (l *Ledger) SetSpendCap(fn SpendCapFunc) {
	if l != nil {
		l.spendCap = fn
	}
}

// monthStart is the first day of the budget month that holds day (YYYY-MM-DD).
func monthStart(day string) string {
	if len(day) < len("2006-01") {
		return day
	}
	return day[:len("2006-01")] + "-01"
}

// gate is steps 1–3: limited=false → not gated (err nil); err non-nil → refuse.
func (l *Ledger) gate(ctx context.Context, day string) (limited bool, err error) {
	if l.spendCap == nil {
		return false, nil
	}
	capUSD, limited, err := l.spendCap(ctx)
	if err != nil {
		return true, fmt.Errorf("%w: the team's cap could not be read: %v", ErrSpendUnrecorded, err)
	}
	if !limited {
		return false, nil
	}
	sr, ok := l.store.(spendReader)
	if !ok {
		return true, fmt.Errorf("%w: this ledger cannot sum a month", ErrSpendUnrecorded)
	}
	wctx, cancel := writeContext(ctx, l.beginTimeout)
	spent, err := sr.SpendSince(wctx, monthStart(day))
	cancel()
	if err != nil {
		return true, fmt.Errorf("%w: the month's spend could not be read: %v", ErrSpendUnrecorded, err)
	}
	if spent.GreaterThanOrEqual(capUSD) {
		return true, &SpendCapError{CapUSD: capUSD, SpentUSD: spent}
	}
	return true, nil
}

// today is the budget day of now (the day the next row would be stamped with).
func (l *Ledger) today() string {
	return entity.BudgetDayKey(l.now().UTC(), l.timezone())
}

// CheckCap is the gate without a row: the door of an AI method and a design run's pre-flight ask it
// before any work. nil = the call may go (or the team has no cap); ErrSpendCapReached / ErrSpendUnrecorded
// otherwise. A nil ledger, or one without a store, has nothing to check.
func (l *Ledger) CheckCap(ctx context.Context) error {
	if l.off() {
		return nil
	}
	_, err := l.gate(ctx, l.today())
	return err
}

// Open is Begin for a call that may be refused: the gate, then the row. err non-nil → the call must
// NOT be made (nothing was written). A team that is not gated gets Begin's handle and never an error.
// A nil ledger returns nil, nil, as Begin does.
func (l *Ledger) Open(ctx context.Context, s entity.AICallStart) (*CallHandle, error) {
	if l.off() {
		return nil, nil
	}
	s = l.prepare(ctx, s)
	limited, err := l.gate(ctx, s.DayLocal)
	if err != nil {
		slog.Default().WarnContext(ctx, "ai ledger: a paid call was refused before it left",
			append(startAttrs(s), slog.String("err", err.Error()))...)
		return nil, err
	}
	if !limited {
		return l.begin(ctx, s), nil
	}
	h := &CallHandle{Start: s}
	wctx, cancel := writeContext(ctx, l.beginTimeout)
	id, err := l.store.BeginCall(wctx, s)
	cancel()
	if err != nil {
		slog.Default().ErrorContext(ctx, "ai ledger: the row of a capped team's call could not be opened; "+
			"the call is refused (fail closed)", append(startAttrs(s), slog.String("err", err.Error()))...)
		return nil, fmt.Errorf("%w: %v", ErrSpendUnrecorded, err)
	}
	h.Started = l.now()
	h.ID = id
	return h, nil
}
