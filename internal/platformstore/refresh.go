package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// RefreshTeamSession swaps a team session that a change of the person's rights ended (marked by
// revokeTeamSessionsTx with rights) for a new live session newSID in the same device chain (accounts-
// flow D1). It opens one only while all of these hold, read under the one lock order of every team
// write (team → account → membership → sessions):
//   - the team is active or read-only, the account active, the membership (teamID, userID) active;
//   - oldSID is this user's team session in this team, revoked, still marked (no other ending since:
//     sign-out, other devices, password change or reset, removal and a fresh join all clear the mark);
//   - the session it hangs on (its parent, the head of the device chain), if any, is not revoked.
//
// The mark is spent in the same transaction (single use). An old session that was the head of its
// chain hands its children (a root bridged from it) over to the new one, so the device stays one
// chain. ok=false and nothing written on any refusal. The caller reads the rights after the commit:
// a rights change that runs after it revokes and marks the new session in turn.
func (s *Store) RefreshTeamSession(ctx context.Context, oldSID, newSID string, userID, teamID int64, now time.Time) (User, bool, error) {
	if oldSID == "" || newSID == "" || oldSID == newSID || userID <= 0 || teamID <= 0 {
		return User{}, false, nil
	}
	now = now.UTC()
	var (
		out User
		ok  bool
	)
	err := s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		out, ok = User{}, false
		st, err := shareTeamTx(ctx, tx, teamID)
		if err != nil {
			return err
		}
		if st != "active" && st != "suspended" {
			return nil
		}
		u, err := lockUserByID(ctx, tx, userID)
		if errors.Is(err, ErrUserNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive {
			return nil
		}
		var rows []int64
		if err := tx.SelectContext(ctx, &rows, `SELECT user_id FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active' FOR UPDATE`, teamID, userID); err != nil {
			return fmt.Errorf("platformstore: refresh: lock membership: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		var old []struct {
			Parent sql.NullString `db:"parent_sid"`
		}
		if err := tx.SelectContext(ctx, &old, `SELECT parent_sid FROM user_session
WHERE sid = ? AND user_id = ? AND team_id = ? AND aud = 'team'
  AND revoked_at IS NOT NULL AND rights_revoked_at IS NOT NULL FOR UPDATE`, oldSID, userID, teamID); err != nil {
			return fmt.Errorf("platformstore: refresh: old session: %w", err)
		}
		if len(old) == 0 {
			return nil
		}
		parent := old[0].Parent.String
		if parent != "" {
			var live []string
			if err := tx.SelectContext(ctx, &live, `SELECT sid FROM user_session
WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`, parent, userID); err != nil {
				return fmt.Errorf("platformstore: refresh: chain head: %w", err)
			}
			if len(live) == 0 {
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE user_session SET rights_revoked_at = NULL WHERE sid = ?`, oldSID); err != nil {
			return fmt.Errorf("platformstore: refresh: spend: %w", err)
		}
		// Children first: the session cap (createSessionTx) evicts whole branches, and the new row is
		// the branch they belong to now.
		if parent == "" {
			if _, err := tx.ExecContext(ctx, `UPDATE user_session SET parent_sid = ? WHERE parent_sid = ? AND user_id = ?`,
				newSID, oldSID, userID); err != nil {
				return fmt.Errorf("platformstore: refresh: chain: %w", err)
			}
		}
		if err := createSessionTx(ctx, tx, newSID, userID, teamID, SessionTeam, parent, u.CredGen, now); err != nil {
			return err
		}
		out, ok = u, true
		return nil
	})
	if err != nil {
		return User{}, false, err
	}
	return out, ok, nil
}

// MarkRightsRevoked ends a live session as a rights change would (revoked and marked): a token that
// RefreshTeamSession minted while the rights were mid-write carries none, and its next call swaps it
// again once they settle. A session already ended (for any reason) is left as it is.
func (s *Store) MarkRightsRevoked(ctx context.Context, sid string, now time.Time) error {
	now = now.UTC()
	if _, err := s.db.ExecContext(ctx, `UPDATE user_session SET revoked_at = ?, rights_revoked_at = ?
WHERE sid = ? AND aud = 'team' AND revoked_at IS NULL`, now, now, sid); err != nil {
		return fmt.Errorf("platformstore: mark rights revoked: %w", err)
	}
	return nil
}
