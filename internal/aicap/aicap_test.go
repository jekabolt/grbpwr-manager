package aicap

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// fakeSource answers each team's own cap from a map (absent = no row) and counts its reads.
type fakeSource struct {
	caps  map[int64]decimal.NullDecimal
	err   error
	reads int
}

func (f *fakeSource) AICapFor(_ context.Context, teamID int64) (decimal.NullDecimal, error) {
	f.reads++
	if f.err != nil {
		return decimal.NullDecimal{}, f.err
	}
	return f.caps[teamID], nil
}

func own(usd string) decimal.NullDecimal {
	return decimal.NewNullDecimal(decimal.RequireFromString(usd))
}

func teamCtx(id int64) context.Context {
	return tenant.With(context.Background(), tenant.Team{ID: id, Slug: "t", DBName: "db"})
}

var twenty = decimal.NewFromInt(20)

// TestTeamOneAndNonTeamModeAreHardExemptBeforeTheControlPlane — even an explicit row or a source
// error is irrelevant: the resolver does not call AICapFor at all.
// MUTATION: moving the exemption after c.own makes reads=1 (and the error case returns an error).
func TestTeamOneAndNonTeamModeAreHardExemptBeforeTheControlPlane(t *testing.T) {
	for name, tc := range map[string]struct {
		src *fakeSource
		ctx context.Context
	}{
		"team one row":   {src: &fakeSource{caps: map[int64]decimal.NullDecimal{1: own("500")}}, ctx: teamCtx(tenant.TeamOneID)},
		"team one error": {src: &fakeSource{err: errors.New("control plane down")}, ctx: teamCtx(tenant.TeamOneID)},
		"no team row":    {src: &fakeSource{caps: map[int64]decimal.NullDecimal{1: own("500")}}, ctx: context.Background()},
		"no team error":  {src: &fakeSource{err: errors.New("control plane down")}, ctx: context.Background()},
	} {
		t.Run(name, func(t *testing.T) {
			got, limited, err := New(tc.src, twenty, true).For(tc.ctx)
			require.NoError(t, err)
			require.False(t, limited)
			require.True(t, got.IsZero())
			require.Zero(t, tc.src.reads, "hard exemption happens before AICapFor")
		})
	}
}

// MUTATION: treating an absent/NULL row as no cap, or ignoring a positive own cap, makes these cases
// red; an explicit zero remains the team's opt-out from the installation default.
func TestAnotherTeamGetsItsOwnCapOrTheDefault(t *testing.T) {
	ctx := teamCtx(7)

	got, limited, err := New(&fakeSource{}, twenty, true).For(ctx)
	require.NoError(t, err)
	require.True(t, limited, "no row → the installation default")
	require.True(t, got.Equal(twenty))

	got, limited, err = New(&fakeSource{caps: map[int64]decimal.NullDecimal{7: {}}}, twenty, true).For(ctx)
	require.NoError(t, err)
	require.True(t, limited, "NULL → the installation default")
	require.True(t, got.Equal(twenty))

	_, limited, err = New(&fakeSource{}, decimal.Zero, false).For(ctx)
	require.NoError(t, err)
	require.False(t, limited, "default switched off (TEAM_AI_CAP_USD=off)")

	_, limited, err = New(&fakeSource{caps: map[int64]decimal.NullDecimal{7: own("0")}}, twenty, true).For(ctx)
	require.NoError(t, err)
	require.False(t, limited, "own 0 = this team has no cap")

	got, limited, err = New(&fakeSource{caps: map[int64]decimal.NullDecimal{7: own("75.50")}}, twenty, true).For(ctx)
	require.NoError(t, err)
	require.True(t, limited)
	require.True(t, got.Equal(decimal.RequireFromString("75.50")), "own cap wins over the default")
}

// TestAnotherTeamsUnreadableCapIsAnError — fail closed: the ledger refuses the call.
func TestAnotherTeamsUnreadableCapIsAnError(t *testing.T) {
	_, limited, err := New(&fakeSource{err: errors.New("control plane down")}, twenty, true).For(teamCtx(7))
	require.Error(t, err)
	require.True(t, limited, "a control-plane failure fails closed")
}

type blockingSource struct {
	deadline time.Duration
}

func (s *blockingSource) AICapFor(ctx context.Context, _ int64) (decimal.NullDecimal, error) {
	deadline, ok := ctx.Deadline()
	if ok {
		s.deadline = time.Until(deadline)
	}
	<-ctx.Done()
	return decimal.NullDecimal{}, ctx.Err()
}

// TestAnotherTeamsControlPlaneReadIsBounded — a source that never answers is cancelled at the cap
// read bound and returned as a limited-team error (the ledger maps it to spend-unrecorded/Unavailable).
// MUTATION: passing ctx directly to AICapFor hangs until the test's one-second parent deadline.
func TestAnotherTeamsControlPlaneReadIsBounded(t *testing.T) {
	src := &blockingSource{}
	c := New(src, twenty, true)
	require.Equal(t, ControlPlaneTimeout, c.readTimeout)
	c.readTimeout = 10 * time.Millisecond
	parent, cancel := context.WithTimeout(teamCtx(7), time.Second)
	defer cancel()
	started := time.Now()
	_, limited, err := c.For(parent)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, limited)
	require.Less(t, time.Since(started), 500*time.Millisecond)
	require.Positive(t, src.deadline)
	require.LessOrEqual(t, src.deadline, 15*time.Millisecond)
}

func TestACapIsRememberedForHalfAMinuteAndErrorsAreNot(t *testing.T) {
	src := &fakeSource{caps: map[int64]decimal.NullDecimal{7: own("5")}}
	c := New(src, twenty, true)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	ctx := teamCtx(7)

	_, _, _ = c.For(ctx)
	_, _, _ = c.For(ctx)
	require.Equal(t, 1, src.reads)

	src.caps[7] = own("9")
	now = now.Add(CacheTTL + time.Second)
	got, _, _ := c.For(ctx)
	require.Equal(t, 2, src.reads)
	require.True(t, got.Equal(decimal.NewFromInt(9)), "an operator's change arrives after the window")

	src.err = errors.New("down")
	now = now.Add(CacheTTL + time.Second)
	_, _, err := c.For(ctx)
	require.Error(t, err)
	_, _, err = c.For(ctx)
	require.Error(t, err)
	require.Equal(t, 4, src.reads, "an error is asked again, not remembered")
}

func TestNilCapsHasNoCap(t *testing.T) {
	var c *Caps
	_, limited, err := c.For(teamCtx(7))
	require.NoError(t, err)
	require.False(t, limited)
}
