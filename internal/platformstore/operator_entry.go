package platformstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
)

// OperatorEntry binds the code to the team resolved from X-Team. SchemaBehind is
// the in-memory schema check, run on the locked team before spending the code.
type OperatorEntry struct {
	TokenHash, Verifier string
	TeamID              int64
	SID                 string
	Live                SessionLiveness
	Now                 time.Time
	SchemaBehind        func(tenant.Team) bool
}

// ErrTeamUpdating leaves a valid operator code available for a retry.
var ErrTeamUpdating = errors.New("platformstore: team is being updated")

// ConsoleSession is the issuing session as read under the account lock.
type ConsoleSession struct {
	Aud       string    `db:"aud"`
	CreatedAt time.Time `db:"created_at"`
}

// OperatorHandoff carries the console's opening time to bound the new token's expiry.
type OperatorHandoff struct {
	User    User
	Team    tenant.Team
	Console ConsoleSession
}

// ExchangeOperatorEntry opens a session without membership. The unlocked lookup
// identifies the rows to lock in DeleteTeam order, team → account → console → code.
// Recheck the binding under lock before consuming the code and inserting its child.
func (s *Store) ExchangeOperatorEntry(ctx context.Context, p OperatorEntry) (OperatorHandoff, error) {
	var owner struct {
		UserID int64  `db:"user_id"`
		Parent string `db:"parent_sid"`
	}
	if err := s.db.GetContext(ctx, &owner, `SELECT user_id, parent_sid FROM email_token
WHERE token_hash = ? AND purpose = 'handoff' AND team_id = ? AND parent_sid <> ''
  AND used_at IS NULL AND expires_at > ?`, p.TokenHash, p.TeamID, p.Now); err != nil {
		if isNoRows(err) {
			return OperatorHandoff{}, ErrTokenInvalid
		}
		return OperatorHandoff{}, fmt.Errorf("platformstore: find operator code: %w", err)
	}
	var res OperatorHandoff
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		var tr teamRow
		if err := tx.GetContext(ctx, &tr, `SELECT `+teamColumns+` FROM team WHERE id = ? FOR SHARE`, p.TeamID); err != nil {
			if isNoRows(err) {
				return ErrTokenInvalid
			}
			return fmt.Errorf("platformstore: operator hand-off team: %w", err)
		}
		u, err := lockUserByID(ctx, tx, owner.UserID)
		if errors.Is(err, ErrUserNotFound) {
			return ErrTokenInvalid
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive || !u.IsOperator || u.PasswordSetTeam.Valid {
			return ErrTokenInvalid
		}
		// Sessions opened before migration 0031 have no generation. A recorded
		// generation must still be current, even if the row is unrevoked.
		var console ConsoleSession
		if err := tx.GetContext(ctx, &console, `SELECT aud, created_at FROM user_session
WHERE sid = ? AND user_id = ? AND aud = 'console' AND team_id IS NULL AND parent_sid IS NULL
  AND revoked_at IS NULL AND (cred_gen IS NULL OR cred_gen = ?) FOR SHARE`, owner.Parent, u.ID, u.CredGen); err != nil {
			if isNoRows(err) {
				return ErrTokenInvalid
			}
			return fmt.Errorf("platformstore: operator hand-off console: %w", err)
		}
		if !p.Live.headLive(SessionConsole, console.CreatedAt) {
			return ErrTokenInvalid
		}
		var t tokenRow
		if err := tx.GetContext(ctx, &t, `SELECT `+tokenColumns+` FROM email_token
WHERE token_hash = ? AND purpose = 'handoff' FOR UPDATE`, p.TokenHash); err != nil {
			if isNoRows(err) {
				return ErrTokenInvalid
			}
			return fmt.Errorf("platformstore: lock operator hand-off: %w", err)
		}
		if t.UsedAt.Valid || !t.ExpiresAt.After(p.Now) || !t.TeamID.Valid || t.TeamID.Int64 != p.TeamID ||
			t.UserID != u.ID || !t.ParentSID.Valid || t.ParentSID.String != owner.Parent ||
			!VerifierMatches(t.CodeHash.String, p.Verifier) {
			return ErrTokenInvalid
		}
		team := tr.team()
		if team.Status == tenant.StatusProvisioning {
			return ErrTeamNotReady
		}
		if !team.Status.Enterable() {
			return ErrTokenInvalid
		}
		if p.SchemaBehind != nil && p.SchemaBehind(team) {
			return ErrTeamUpdating
		}
		if err := consumeTx(ctx, tx, t.ID, p.Now); err != nil {
			return err
		}
		if err := createSessionTx(ctx, tx, p.SID, u.ID, p.TeamID, SessionTeam, owner.Parent, u.CredGen, p.Now); err != nil {
			return err
		}
		res = OperatorHandoff{User: u, Team: team, Console: console}
		return nil
	})
	return res, err
}
