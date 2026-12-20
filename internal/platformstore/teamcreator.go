package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

// ErrCreatorNotOwner: the person named as a team's creator is not an active owner of it.
var ErrCreatorNotOwner = errors.New("platformstore: the creator must be an active owner")

// SetTeamCreator records who created the team (the operator console's only way to set it; a team
// made on the platform records it at CreateTeam). handle must be an active owner of the team. The
// team row is locked first, then the membership (the order of RevokeMemberSessions). Returns the
// handle recorded before ("" = none) and the new creator's user id. Recording the same person again
// changes nothing. A deadlock victim is retried (inTxRetry), then ErrTryAgain.
func (s *Store) SetTeamCreator(ctx context.Context, teamID int64, handle string) (prev string, userID int64, err error) {
	err = s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		prev, userID = "", 0
		var by sql.NullInt64
		if err := tx.GetContext(ctx, &by, `SELECT created_by FROM team WHERE id = ? FOR UPDATE`, teamID); err != nil {
			if isNoRows(err) {
				return ErrTeamNotFound
			}
			return fmt.Errorf("platformstore: lock team: %w", err)
		}
		if err := tx.GetContext(ctx, &userID, `SELECT m.user_id FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = ? AND u.handle = ? AND m.role = 'owner' AND m.status = 'active' AND u.status = 'active'
FOR SHARE OF m`, teamID, handle); err != nil {
			if isNoRows(err) {
				return ErrCreatorNotOwner
			}
			return fmt.Errorf("platformstore: read creator: %w", err)
		}
		if by.Valid {
			if err := tx.GetContext(ctx, &prev, `SELECT handle FROM platform_user WHERE id = ?`, by.Int64); err != nil && !isNoRows(err) {
				return fmt.Errorf("platformstore: read previous creator: %w", err)
			}
			if by.Int64 == userID {
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE team SET created_by = ? WHERE id = ?`, userID, teamID); err != nil {
			return fmt.Errorf("platformstore: set creator: %w", err)
		}
		return nil
	})
	return prev, userID, err
}
