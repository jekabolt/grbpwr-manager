package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// AuthAttemptPolicy is one persistent authentication-failure window. The request that records
// failure MaxFailures still receives the ordinary authentication refusal; the next request sees
// the block before doing password or code work.
type AuthAttemptPolicy struct {
	Window      time.Duration
	MaxFailures int
	BlockFor    time.Duration
}

// authAttemptRetention bounds dead rows. Cleanup is opportunistic after a recorded failure, so it
// needs no process-local ticker and runs after a restart too.
const authAttemptRetention = 48 * time.Hour

type authAttemptRow struct {
	WindowStarted time.Time    `db:"window_started_at"`
	Count         int          `db:"attempt_count"`
	BlockedUntil  sql.NullTime `db:"blocked_until"`
}

func validAttempt(key string, p AuthAttemptPolicy) error {
	if len(key) != 64 || strings.Trim(key, "0123456789abcdef") != "" {
		return errors.New("platformstore: invalid auth attempt key")
	}
	if p.Window <= 0 || p.MaxFailures <= 0 || p.MaxFailures > 65535 || p.BlockFor <= 0 {
		return errors.New("platformstore: invalid auth attempt policy")
	}
	return nil
}

func authAttemptBlockedTx(ctx context.Context, tx sqlx.QueryerContext, key string, now time.Time) (bool, error) {
	var until sql.NullTime
	err := sqlx.GetContext(ctx, tx, &until, `SELECT blocked_until FROM auth_attempt WHERE attempt_key = ?`, key)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("platformstore: read auth attempt: %w", err)
	}
	return until.Valid && now.Before(until.Time), nil
}

// The seed is INSERT … ON DUPLICATE KEY UPDATE, not INSERT IGNORE: IGNORE takes a shared lock on an
// existing row, so two parallel guesses both hold it and deadlock on the FOR UPDATE that follows;
// the no-op update takes the exclusive lock at once and the second guess simply waits.
func lockAuthAttemptBlockedTx(ctx context.Context, tx *sqlx.Tx, key string, now time.Time) (bool, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_attempt
(attempt_key, window_started_at, attempt_count, blocked_until, updated_at) VALUES (?, ?, 0, NULL, ?)
ON DUPLICATE KEY UPDATE attempt_key = attempt_key`, key, now, now); err != nil {
		return false, fmt.Errorf("platformstore: seed auth attempt: %w", err)
	}
	var until sql.NullTime
	err := tx.GetContext(ctx, &until, `SELECT blocked_until FROM auth_attempt WHERE attempt_key = ? FOR UPDATE`, key)
	if err != nil {
		return false, fmt.Errorf("platformstore: lock auth attempt: %w", err)
	}
	return until.Valid && now.Before(until.Time), nil
}

// ReserveAuthAttempt atomically reserves one credential check. At most MaxFailures reservations
// in one window return allowed=true: the reservation that reaches the threshold is allowed to run,
// while every later request is refused before its expensive password check. A successful check must
// call ClearAuthAttempt.
func (s *Store) ReserveAuthAttempt(ctx context.Context, key string, now time.Time, p AuthAttemptPolicy) (allowed bool, err error) {
	if err := validAttempt(key, p); err != nil {
		return false, err
	}
	now = now.UTC().Truncate(time.Millisecond)
	err = s.inTx(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_attempt
(attempt_key, window_started_at, attempt_count, blocked_until, updated_at) VALUES (?, ?, 0, NULL, ?)
ON DUPLICATE KEY UPDATE attempt_key = attempt_key`, key, now, now); err != nil {
			return fmt.Errorf("platformstore: seed auth attempt: %w", err)
		}
		var row authAttemptRow
		if err := tx.GetContext(ctx, &row, `SELECT window_started_at, attempt_count, blocked_until
FROM auth_attempt WHERE attempt_key = ? FOR UPDATE`, key); err != nil {
			return fmt.Errorf("platformstore: lock auth attempt: %w", err)
		}
		if row.BlockedUntil.Valid && now.Before(row.BlockedUntil.Time) {
			return nil
		}
		if row.BlockedUntil.Valid || !now.Before(row.WindowStarted.Add(p.Window)) {
			row.WindowStarted, row.Count, row.BlockedUntil = now, 0, sql.NullTime{}
		}
		row.Count++
		var until any
		if row.Count >= p.MaxFailures {
			until = now.Add(p.BlockFor)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE auth_attempt SET window_started_at = ?, attempt_count = ?,
blocked_until = ?, updated_at = ? WHERE attempt_key = ?`, row.WindowStarted, row.Count, until, now, key); err != nil {
			return fmt.Errorf("platformstore: reserve auth attempt: %w", err)
		}
		allowed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if err := cleanAuthAttempts(ctx, s.db, now); err != nil {
		return allowed, err
	}
	return allowed, nil
}

// AuthAttemptBlocked reports whether key is currently blocked. Expired rows are treated as open;
// RecordAuthFailure resets their window under a row lock.
func (s *Store) AuthAttemptBlocked(ctx context.Context, key string, now time.Time, p AuthAttemptPolicy) (bool, error) {
	if err := validAttempt(key, p); err != nil {
		return false, err
	}
	return authAttemptBlockedTx(ctx, s.db, key, now.UTC().Truncate(time.Millisecond))
}

// RecordAuthFailure atomically adds one failure. It returns blocked=true when the key was already
// blocked or this failure reached the threshold. Callers keep the threshold failure's ordinary
// auth response and use AuthAttemptBlocked to refuse the next request.
func (s *Store) RecordAuthFailure(ctx context.Context, key string, now time.Time, p AuthAttemptPolicy) (blocked bool, err error) {
	if err := validAttempt(key, p); err != nil {
		return false, err
	}
	now = now.UTC().Truncate(time.Millisecond)
	err = s.inTx(ctx, func(tx *sqlx.Tx) error {
		var txErr error
		blocked, txErr = recordAuthFailureTx(ctx, tx, key, now, p)
		return txErr
	})
	if err != nil {
		return false, err
	}
	if err := cleanAuthAttempts(ctx, s.db, now); err != nil {
		return blocked, err
	}
	return blocked, nil
}

// cleanAuthAttempts bounds opportunistic cleanup work. It is called after every committed failure
// or password reservation, including failures recorded inside code-verification transactions.
func cleanAuthAttempts(ctx context.Context, e sqlx.ExecerContext, now time.Time) error {
	_, err := e.ExecContext(ctx, `DELETE FROM auth_attempt WHERE updated_at < ?
AND (blocked_until IS NULL OR blocked_until <= ?) LIMIT 100`, now.Add(-authAttemptRetention), now)
	if err != nil {
		return fmt.Errorf("platformstore: clean auth attempts: %w", err)
	}
	return nil
}

// ClearAuthAttempt forgets failures after a successful credential check.
func (s *Store) ClearAuthAttempt(ctx context.Context, key string) error {
	if len(key) != 64 || strings.Trim(key, "0123456789abcdef") != "" {
		return errors.New("platformstore: invalid auth attempt key")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM auth_attempt WHERE attempt_key = ?`, key); err != nil {
		return fmt.Errorf("platformstore: clear auth attempt: %w", err)
	}
	return nil
}

func clearAuthAttemptTx(ctx context.Context, tx *sqlx.Tx, key string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_attempt WHERE attempt_key = ?`, key); err != nil {
		return fmt.Errorf("platformstore: clear auth attempt: %w", err)
	}
	return nil
}

func recordAuthFailureTx(ctx context.Context, tx *sqlx.Tx, key string, now time.Time, p AuthAttemptPolicy) (bool, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO auth_attempt
(attempt_key, window_started_at, attempt_count, blocked_until, updated_at) VALUES (?, ?, 0, NULL, ?)
ON DUPLICATE KEY UPDATE attempt_key = attempt_key`, key, now, now); err != nil {
		return false, fmt.Errorf("platformstore: seed auth attempt: %w", err)
	}
	var row authAttemptRow
	err := tx.GetContext(ctx, &row, `SELECT window_started_at, attempt_count, blocked_until
FROM auth_attempt WHERE attempt_key = ? FOR UPDATE`, key)
	if err != nil {
		return false, fmt.Errorf("platformstore: lock auth attempt: %w", err)
	}
	if row.BlockedUntil.Valid && now.Before(row.BlockedUntil.Time) {
		return true, nil
	}
	if !now.Before(row.WindowStarted.Add(p.Window)) {
		row.WindowStarted, row.Count = now, 0
	}
	row.Count++
	var until any
	blocked := row.Count >= p.MaxFailures
	if blocked {
		until = now.Add(p.BlockFor)
	}
	_, err = tx.ExecContext(ctx, `UPDATE auth_attempt SET window_started_at = ?, attempt_count = ?,
blocked_until = ?, updated_at = ? WHERE attempt_key = ?`, row.WindowStarted, row.Count, until, now, key)
	return blocked, err
}
