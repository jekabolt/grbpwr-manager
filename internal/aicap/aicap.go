// Package aicap answers the monthly AI spend cap of the team in a context (teams-guard lane 3).
// Its For is the aiprov.SpendCapFunc the ledger asks before every paid call of a team.
//
// THE RULE:
//   - team #1 (the owner's), and a context with no team (the single-team installation), are hard
//     exempt before any control-plane read. The owner's work never stops on cap bookkeeping.
//   - every other team: its own cap (0 = no cap, > 0 = that cap), else the installation default
//     (TEAM_AI_CAP_USD, $20 when unset; "0"/"off" = no default cap). A cap that cannot be read is an
//     error, and the ledger refuses the call (fail closed): an unknown cap is not a missing one.
//
// A read is remembered for CacheTTL per team, so a busy team costs the control plane one query per
// half minute; an operator's change reaches the call path within that window. Errors are not
// remembered. Every read has ControlPlaneTimeout; a stalled control plane therefore fails closed
// instead of consuming the AI request's whole deadline.
package aicap

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

const (
	// CacheTTL is how long one team's cap is remembered.
	CacheTTL = 30 * time.Second
	// ControlPlaneTimeout bounds the control-plane read on an AI request.
	ControlPlaneTimeout = 2 * time.Second
)

// Source reads one team's own cap: Valid false = the team has none (no row, or NULL).
// platformstore.Store implements it (AICapFor).
type Source interface {
	AICapFor(ctx context.Context, teamID int64) (decimal.NullDecimal, error)
}

type entry struct {
	own   decimal.NullDecimal
	until time.Time
}

// Caps resolves caps. The zero value is not usable; build it with New.
type Caps struct {
	src         Source
	defCap      decimal.Decimal
	defLimited  bool
	now         func() time.Time
	readTimeout time.Duration

	mu    sync.Mutex
	cache map[int64]entry
}

// New builds the resolver over src with the installation default (platformstore Config.AICapDefault).
func New(src Source, defCap decimal.Decimal, defLimited bool) *Caps {
	return &Caps{src: src, defCap: defCap, defLimited: defLimited, now: time.Now,
		readTimeout: ControlPlaneTimeout, cache: map[int64]entry{}}
}

// For is the aiprov.SpendCapFunc: the cap of the team in ctx, whether it applies, or an error
// (another team's cap could not be read).
func (c *Caps) For(ctx context.Context) (decimal.Decimal, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	team, hasTeam := tenant.From(ctx)
	if !hasTeam || team.ID == tenant.TeamOneID {
		return decimal.Zero, false, nil
	}
	if c == nil || c.src == nil {
		return decimal.Zero, false, nil
	}
	teamID := team.ID
	own, err := c.own(ctx, teamID)
	if err != nil {
		return decimal.Zero, true, fmt.Errorf("aicap: team cap: %w", err)
	}
	if own.Valid {
		if own.Decimal.IsPositive() {
			return own.Decimal, true, nil
		}
		return decimal.Zero, false, nil // 0 = this team has no cap
	}
	if !c.defLimited {
		return decimal.Zero, false, nil
	}
	return c.defCap, true, nil
}

func (c *Caps) own(ctx context.Context, teamID int64) (decimal.NullDecimal, error) {
	now := c.now()
	c.mu.Lock()
	e, ok := c.cache[teamID]
	c.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.own, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bound := c.readTimeout
	if bound <= 0 {
		bound = ControlPlaneTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, bound)
	own, err := c.src.AICapFor(rctx, teamID)
	cancel()
	if err != nil {
		return decimal.NullDecimal{}, err
	}
	c.mu.Lock()
	c.cache[teamID] = entry{own: own, until: now.Add(CacheTTL)}
	c.mu.Unlock()
	return own, nil
}
