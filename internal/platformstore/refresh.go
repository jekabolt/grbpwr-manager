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
// MarkTTL: a session a rights change ended can be swapped for a day; after that, a sign-in.
const MarkTTL = 24 * time.Hour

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
			Parent  sql.NullString `db:"parent_sid"`
			Created time.Time      `db:"created_at"`
		}
		// Swappable: marked within MarkTTL, and opened (or kept alive by a password change of its own
		// device) under the account's current credential generation — no password change or reset, by
		// any binary, leaves one behind.
		if err := tx.SelectContext(ctx, &old, `SELECT parent_sid, created_at FROM user_session
WHERE sid = ? AND user_id = ? AND team_id = ? AND aud = 'team'
  AND revoked_at IS NOT NULL AND rights_revoked_at IS NOT NULL AND rights_revoked_at >= ?
  AND cred_gen = ? FOR UPDATE`, oldSID, userID, teamID, now.Add(-MarkTTL), u.CredGen); err != nil {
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
		// The device chain's age does not move: a bridged root's hand-off window counts from its head.
		if _, err := tx.ExecContext(ctx, `UPDATE user_session SET created_at = ? WHERE sid = ?`, old[0].Created, newSID); err != nil {
			return fmt.Errorf("platformstore: refresh: chain age: %w", err)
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

// clearUserRightsMarksTx: no session of the person a rights change ended can be swapped any more
// (the account is deleted or restored).
func clearUserRightsMarksTx(ctx context.Context, tx *sqlx.Tx, userID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE user_session SET rights_revoked_at = NULL
WHERE user_id = ? AND rights_revoked_at IS NOT NULL`, userID); err != nil {
		return fmt.Errorf("platformstore: clear rights marks: %w", err)
	}
	return nil
}

// clearTeamRightsMarksTx: no session in the team a rights change ended can be swapped any more (the
// team is deleted or restored).
func clearTeamRightsMarksTx(ctx context.Context, tx *sqlx.Tx, teamID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE user_session SET rights_revoked_at = NULL
WHERE team_id = ? AND rights_revoked_at IS NOT NULL`, teamID); err != nil {
		return fmt.Errorf("platformstore: clear team rights marks: %w", err)
	}
	return nil
}

// RevokeRightsSessions ends, revoked and marked, every live team session of an active member
// (userID, teamID) — the last step of a role change, after its mirror into the team database (D1): a
// token RefreshTeamSession minted while the role and its mirror were still moving (two changes back to
// back) dies here and swaps again for the rights the mirror settled on. Lock order team (FOR SHARE) →
// account → membership → sessions. A member gone or a team not usable: nothing (the removal or
// closing already ended the sessions).
func (s *Store) RevokeRightsSessions(ctx context.Context, userID, teamID int64, now time.Time) (MemberChange, error) {
	var out MemberChange
	err := s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		out = MemberChange{}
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
		var rows []int64
		if err := tx.SelectContext(ctx, &rows, `SELECT user_id FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active' FOR UPDATE`, teamID, userID); err != nil {
			return fmt.Errorf("platformstore: rights sessions: lock membership: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		revoked, err := revokeTeamSessionsTx(ctx, tx, userID, teamID, now.UTC(), true)
		if err != nil {
			return err
		}
		out = MemberChange{Handle: u.Handle, RevokedSessions: revoked}
		return nil
	})
	return out, err
}
