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
//  2. starts one database transaction and locks the team's ai_settings singleton;
//  3. reads this budget month's liability: real costs plus a conservative ceiling for every
//     dispatching or otherwise unpriced non-free row;
//  4. refuses with ErrSpendCapReached when that is at or above the cap, otherwise opens the call's
//     dispatching row before releasing the lock.
//
// FAIL CLOSED. For a gated team the row IS the permission: a cap that cannot be read, a month that
// cannot be summed or a row that cannot be inserted refuses the call (ErrSpendUnrecorded) and the
// request never leaves — an unrecorded call is spend the cap cannot see. Team #1 without a cap keeps
// the ledger's old rule (an observer, never a gate): the owner's work does not stop on bookkeeping.
//
// THE CAP IS SOFT BY THE PRICE OF ONE CALL. The last call admitted below the cap may cross it, but its
// dispatching row immediately carries entity.AIUnpricedCallCeilingUSD of liability. Concurrent calls
// serialize behind that row and cannot all spend against the same old total. When a real price lands
// it replaces the ceiling; a finished call whose price remains unknown keeps the ceiling.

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

// spendReader is the one ledger read the pre-flight gate needs. SpendSince includes the conservative
// liability of every unpriced non-free row.
type spendReader interface {
	SpendSince(ctx context.Context, fromDay string) (decimal.Decimal, error)
}

// spendAdmitter performs the capped call's sum/check/insert as one serialized transaction. It is an
// optional extension of dependency.AI so existing ledger observers and generated mocks need no new
// method; a capped call through a store without it fails closed.
type spendAdmitter interface {
	AdmitCall(ctx context.Context, start entity.AICallStart, fromDay string, capUSD decimal.Decimal) (
		id int64, spent decimal.Decimal, admitted bool, err error)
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

// cap resolves step 1: limited=false → not gated; err non-nil → refuse.
func (l *Ledger) cap(ctx context.Context) (capUSD decimal.Decimal, limited bool, err error) {
	if l.spendCap == nil {
		return decimal.Zero, false, nil
	}
	capUSD, limited, err = l.spendCap(ctx)
	if err != nil {
		return decimal.Zero, true, fmt.Errorf("%w: the team's cap could not be read: %v", ErrSpendUnrecorded, err)
	}
	if !limited {
		return decimal.Zero, false, nil
	}
	return capUSD, true, nil
}

// gate is the read-only pre-flight check. Open does not use it: Open admits atomically through
// spendAdmitter so another call cannot slip between this sum and its INSERT.
func (l *Ledger) gate(ctx context.Context, day string) (limited bool, err error) {
	capUSD, limited, err := l.cap(ctx)
	if err != nil || !limited {
		return limited, err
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
	capUSD, limited, err := l.cap(ctx)
	if err != nil {
		slog.Default().WarnContext(ctx, "ai ledger: a paid call was refused before it left",
			append(startAttrs(s), slog.String("err", err.Error()))...)
		return nil, err
	}
	if !limited {
		return l.begin(ctx, s), nil
	}
	sa, ok := l.store.(spendAdmitter)
	if !ok {
		return nil, fmt.Errorf("%w: this ledger cannot serialize capped admission", ErrSpendUnrecorded)
	}
	h := &CallHandle{Start: s}
	wctx, cancel := writeContext(ctx, l.beginTimeout)
	id, spent, admitted, err := sa.AdmitCall(wctx, s, monthStart(s.DayLocal), capUSD)
	cancel()
	if err != nil {
		slog.Default().ErrorContext(ctx, "ai ledger: the row of a capped team's call could not be opened; "+
			"the call is refused (fail closed)", append(startAttrs(s), slog.String("err", err.Error()))...)
		return nil, fmt.Errorf("%w: %v", ErrSpendUnrecorded, err)
	}
	if !admitted {
		err := &SpendCapError{CapUSD: capUSD, SpentUSD: spent}
		slog.Default().WarnContext(ctx, "ai ledger: a paid call was refused before it left",
			append(startAttrs(s), slog.String("err", err.Error()))...)
		return nil, err
	}
	h.Started = l.now()
	h.ID = id
	return h, nil
}
