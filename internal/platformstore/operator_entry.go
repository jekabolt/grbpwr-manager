package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
)

// OperatorEntry binds the code to the normalized X-Team name. TeamID is retained
// only for the legacy ExchangeOperatorHandoff adapter. SchemaBehind is the
// in-memory schema check, run on the locked team before spending the code.
type OperatorEntry struct {
	TokenHash, Verifier, TeamSlug string
	TeamID                        int64
	SID                           string
	Live                          SessionLiveness
	Now                           time.Time
	SchemaBehind                  func(tenant.Team) bool
}

// ErrTeamUpdating leaves a valid operator code available for a retry.
var ErrTeamUpdating = errors.New("platformstore: team is being updated")

// ConsoleSession is the issuing session as read under the account lock.
type ConsoleSession struct {
	SID       string         `db:"sid"`
	UserID    int64          `db:"user_id"`
	TeamID    sql.NullInt64  `db:"team_id"`
	Aud       string         `db:"aud"`
	CreatedAt time.Time      `db:"created_at"`
	ParentSID sql.NullString `db:"parent_sid"`
	RevokedAt sql.NullTime   `db:"revoked_at"`
	CredGen   sql.NullInt64  `db:"cred_gen"`
}

// OperatorHandoff carries the console's opening time to bound the new token's expiry.
type OperatorHandoff struct {
	User    User
	Team    tenant.Team
	Console ConsoleSession
}

// ExchangeOperatorEntry opens a session without membership. The first lookup is
// only by hash and purpose. A live code then identifies every row to lock in the
// control-plane order: team → account → console → code. All bindings are
// decided together after those reads. A refusal consumes the code and commits;
// only a usable code whose team is preparing or updating remains retryable.
func (s *Store) ExchangeOperatorEntry(ctx context.Context, p OperatorEntry) (OperatorHandoff, error) {
	p.Now = p.Now.UTC().Truncate(time.Millisecond)
	var owner tokenRow
	if err := s.db.GetContext(ctx, &owner, `SELECT `+tokenColumns+` FROM email_token
WHERE token_hash = ? AND purpose = 'handoff'`, p.TokenHash); err != nil {
		if isNoRows(err) {
			return OperatorHandoff{}, ErrTokenInvalid
		}
		return OperatorHandoff{}, fmt.Errorf("platformstore: find operator code: %w", err)
	}
	if owner.UsedAt.Valid || !owner.ExpiresAt.After(p.Now) {
		return OperatorHandoff{}, ErrTokenInvalid
	}
	var res OperatorHandoff
	refused := false
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		var teams []teamRow
		if err := tx.SelectContext(ctx, &teams, `SELECT `+teamColumns+` FROM team WHERE id = ? FOR SHARE`, owner.TeamID.Int64); err != nil {
			return fmt.Errorf("platformstore: operator hand-off team: %w", err)
		}
		var users []User
		if err := tx.SelectContext(ctx, &users, `SELECT `+userColumns+` FROM platform_user WHERE id = ? FOR UPDATE`, owner.UserID); err != nil {
			return fmt.Errorf("platformstore: lock operator hand-off user: %w", err)
		}
		var consoles []ConsoleSession
		if err := tx.SelectContext(ctx, &consoles, `SELECT sid, user_id, team_id, aud, created_at, parent_sid, revoked_at, cred_gen
FROM user_session WHERE sid = ? FOR SHARE`, owner.ParentSID.String); err != nil {
			return fmt.Errorf("platformstore: operator hand-off console: %w", err)
		}
		var locked tokenRow
		if err := tx.GetContext(ctx, &locked, `SELECT `+tokenColumns+` FROM email_token
WHERE token_hash = ? AND purpose = 'handoff' FOR UPDATE`, p.TokenHash); err != nil {
			if isNoRows(err) {
				return ErrTokenInvalid
			}
			return fmt.Errorf("platformstore: lock operator hand-off: %w", err)
		}
		if locked.UsedAt.Valid || !locked.ExpiresAt.After(p.Now) {
			return ErrTokenInvalid
		}

		var team tenant.Team
		if len(teams) == 1 {
			team = teams[0].team()
		}
		var u User
		if len(users) == 1 {
			u = users[0]
		}
		var console ConsoleSession
		if len(consoles) == 1 {
			console = consoles[0]
		}
		teamMatches := p.TeamSlug != "" && team.Slug == p.TeamSlug
		if p.TeamSlug == "" {
			teamMatches = p.TeamID > 0 && team.ID == p.TeamID
		}
		valid := len(teams) == 1 && len(users) == 1 && len(consoles) == 1 &&
			locked.ID == owner.ID && locked.UserID == owner.UserID && locked.TeamID == owner.TeamID &&
			locked.ParentSID == owner.ParentSID && locked.UserID == u.ID &&
			locked.TeamID.Valid && locked.TeamID.Int64 == team.ID && locked.ParentSID.Valid &&
			console.SID == locked.ParentSID.String && console.UserID == u.ID && console.Aud == SessionConsole &&
			!console.TeamID.Valid && !console.ParentSID.Valid && !console.RevokedAt.Valid &&
			console.CredGen.Valid && console.CredGen.Int64 == u.CredGen && p.Live.headLive(SessionConsole, console.CreatedAt) &&
			u.Status == UserActive && u.IsOperator && !u.PasswordSetTeam.Valid && teamMatches &&
			VerifierMatches(locked.CodeHash.String, p.Verifier) &&
			(team.Status == tenant.StatusProvisioning || team.Status.Enterable())
		if !valid {
			if err := consumeTx(ctx, tx, locked.ID, p.Now); err != nil {
				return err
			}
			refused = true
			return nil
		}
		res = OperatorHandoff{User: u, Team: team, Console: console}
		if team.Status == tenant.StatusProvisioning {
			return ErrTeamNotReady
		}
		if p.SchemaBehind != nil && p.SchemaBehind(team) {
			return ErrTeamUpdating
		}
		if err := consumeTx(ctx, tx, locked.ID, p.Now); err != nil {
			return err
		}
		if err := createSessionTx(ctx, tx, p.SID, u.ID, team.ID, SessionTeam, console.SID, u.CredGen, p.Now); err != nil {
			return err
		}
		return nil
	})
	if err == nil && refused {
		err = ErrTokenInvalid
	}
	return res, err
}
