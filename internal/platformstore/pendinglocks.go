package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/jmoiron/sqlx"
)

const pendingAccountLockAttempts = 3

var errPendingTeamSetChanged = errors.New("platformstore: pending team set changed")

// pendingAccountTeamIDs reads the pending teams an unconfirmed account owns. The read is only a
// lock plan: withPendingAccountTeamLocks validates it again after taking the account lock.
func (s *Store) pendingAccountTeamIDs(ctx context.Context, email string) ([]int64, error) {
	var ids []int64
	if err := s.db.SelectContext(ctx, &ids, `SELECT t.id FROM team t
JOIN platform_user u ON u.id = t.created_by
WHERE u.email = ? AND u.status = 'pending' AND t.status = 'pending' ORDER BY t.id`, email); err != nil {
		return nil, fmt.Errorf("platformstore: plan pending team locks: %w", err)
	}
	return ids, nil
}

func lockTeamIDsTx(ctx context.Context, tx *sqlx.Tx, ids []int64) error {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		var locked int64
		if err := tx.GetContext(ctx, &locked, `SELECT id FROM team WHERE id = ? FOR UPDATE`, id); err != nil && !isNoRows(err) {
			return fmt.Errorf("platformstore: lock pending team %d: %w", id, err)
		}
	}
	return nil
}

func plannedTeamIDsContain(planned, actual []int64) bool {
	for _, id := range actual {
		if !slices.Contains(planned, id) {
			return false
		}
	}
	return true
}

// withPendingAccountTeamLocks is the one lock order for operations that may replace or claim a
// pending account: every affected team row in id order, then the account. beforeAccount runs after
// the team locks (join-link rows keep their established place before the account; an invite is
// locked after the account and the membership row, in fn, as JoinTeam's order asks). A team
// committed between the unlocked plan and the account lock is detected without taking it out of
// order; the whole transaction is retried with a fresh plan.
func (s *Store) withPendingAccountTeamLocks(ctx context.Context, email string,
	extra func(context.Context) ([]int64, error), beforeAccount func(*sqlx.Tx) error,
	fn func(*sqlx.Tx, User, error) error) error {
	for range pendingAccountLockAttempts {
		planned, err := s.pendingAccountTeamIDs(ctx, email)
		if err != nil {
			return err
		}
		if extra != nil {
			ids, err := extra(ctx)
			if err != nil {
				return err
			}
			planned = append(planned, ids...)
		}
		slices.Sort(planned)
		planned = slices.Compact(planned)

		tx, err := s.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return fmt.Errorf("platformstore: begin pending account: %w", err)
		}
		err = lockTeamIDsTx(ctx, tx, planned)
		if err == nil && beforeAccount != nil {
			err = beforeAccount(tx)
		}
		var u User
		var userErr error
		if err == nil {
			u, userErr = lockUserByEmail(ctx, tx, email)
			if userErr != nil && !errors.Is(userErr, ErrUserNotFound) {
				err = userErr
			}
		}
		if err == nil && userErr == nil && u.Status == UserPending {
			var actual []int64
			if qerr := tx.SelectContext(ctx, &actual, `SELECT id FROM team
WHERE created_by = ? AND status = 'pending' ORDER BY id`, u.ID); qerr != nil {
				err = fmt.Errorf("platformstore: validate pending team locks: %w", qerr)
			} else if !plannedTeamIDsContain(planned, actual) {
				err = errPendingTeamSetChanged
			}
		}
		if err == nil {
			err = fn(tx, u, userErr)
		}
		if err != nil {
			_ = tx.Rollback()
			if errors.Is(err, errPendingTeamSetChanged) {
				continue
			}
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("platformstore: commit pending account: %w", err)
		}
		return nil
	}
	return fmt.Errorf("%w: pending teams kept changing", ErrTryAgain)
}
