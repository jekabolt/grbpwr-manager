package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/shopspring/decimal"
)

// TEAM AI CAP (teams-guard lane 3): each team's monthly AI spend cap (team_ai_cap, migration 0021).
// cap_usd NULL or no row = the default cap of this installation (TEAM_AI_CAP_USD), 0 = no cap.
// The cap itself is enforced on the call path (aiprov.Ledger.Open, internal/aicap); this file only
// stores it.

// DefaultAICapUSD is the monthly cap of a team with no cap of its own when TEAM_AI_CAP_USD is unset.
const DefaultAICapUSD = 20

// maxAICapUSD is the first amount DECIMAL(12,2) cannot hold (10^10).
func maxAICapUSD() decimal.Decimal { return decimal.New(1, 10) }

// AICapDefault reads AICapUSD (TEAM_AI_CAP_USD) as dollars: a positive amount (cents allowed),
// "0" / "off" = no cap (limited false); empty or unreadable = DefaultAICapUSD (a typo never turns the
// cap off).
func (c Config) AICapDefault() (capUSD decimal.Decimal, limited bool) {
	v := strings.ToLower(strings.TrimSpace(c.AICapUSD))
	if v == "off" || v == "0" {
		return decimal.Zero, false
	}
	if d, err := decimal.NewFromString(v); err == nil && d.IsPositive() && d.LessThan(maxAICapUSD()) {
		return d.Round(2), true
	}
	return decimal.NewFromInt(DefaultAICapUSD), true
}

// AICapFor reads one team's own cap: Valid false = the default (no row, or cap_usd NULL).
func (s *Store) AICapFor(ctx context.Context, teamID int64) (decimal.NullDecimal, error) {
	var v decimal.NullDecimal
	err := s.db.GetContext(ctx, &v, `SELECT cap_usd FROM team_ai_cap WHERE team_id = ?`, teamID)
	if errors.Is(err, sql.ErrNoRows) {
		return decimal.NullDecimal{}, nil
	}
	if err != nil {
		return decimal.NullDecimal{}, fmt.Errorf("platformstore: read ai cap: %w", err)
	}
	return v, nil
}

// SetAICap stores the team's own cap: capUSD > 0, or 0 = no cap.
func (s *Store) SetAICap(ctx context.Context, teamID int64, capUSD decimal.Decimal) error {
	if teamID <= 0 {
		return fmt.Errorf("platformstore: ai cap: bad team %d", teamID)
	}
	if capUSD.IsNegative() || !capUSD.LessThan(maxAICapUSD()) {
		return fmt.Errorf("platformstore: ai cap: %s is out of range", capUSD.String())
	}
	v := capUSD.StringFixed(2)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO team_ai_cap (team_id, cap_usd) VALUES (?, ?)
ON DUPLICATE KEY UPDATE cap_usd = ?`, teamID, v, v); err != nil {
		return fmt.Errorf("platformstore: set ai cap: %w", err)
	}
	return nil
}

// ClearAICap puts the team back on the default cap (cap_usd NULL = TEAM_AI_CAP_USD).
func (s *Store) ClearAICap(ctx context.Context, teamID int64) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO team_ai_cap (team_id, cap_usd) VALUES (?, NULL)
ON DUPLICATE KEY UPDATE cap_usd = NULL`, teamID); err != nil {
		return fmt.Errorf("platformstore: clear ai cap: %w", err)
	}
	return nil
}

// AICapsFor reads the given teams' own caps (for a console list); a team on the default is absent.
func (s *Store) AICapsFor(ctx context.Context, teamIDs []int64) (map[int64]decimal.Decimal, error) {
	out := make(map[int64]decimal.Decimal, len(teamIDs))
	if len(teamIDs) == 0 {
		return out, nil
	}
	q, args, err := sqlx.In(`SELECT team_id, cap_usd FROM team_ai_cap WHERE team_id IN (?) AND cap_usd IS NOT NULL`, teamIDs)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		TeamID int64           `db:"team_id"`
		Cap    decimal.Decimal `db:"cap_usd"`
	}
	if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
		return nil, fmt.Errorf("platformstore: read ai caps: %w", err)
	}
	for _, r := range rows {
		out[r.TeamID] = r.Cap
	}
	return out, nil
}
