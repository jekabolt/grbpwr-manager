package platformstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// An account without an email adds one from its profile (accounts-flow P): a six-digit code goes
// to the new address, and only the typed code writes it, already confirmed. Until then the address
// lives only in the code's email_token row: platform_user.email never holds an unproven address
// (sign-in by email and Google's «same confirmed email» branch both trust that column).

// PurposeEmailAdd is the email_token purpose and the letter template of the add-email code.
const PurposeEmailAdd = "email_add"

// EmailAddLetterWindow is the window of the add-email letter cap per address.
const EmailAddLetterWindow = time.Hour

var (
	// ErrEmailPresent: the account already has an email; the profile adds one only when there is
	// none. Key email_set.
	ErrEmailPresent = errors.New("platformstore: account already has an email")
	// ErrEmailTaken: the typed code was right, but the address now belongs to another account.
	// Key email_taken.
	ErrEmailTaken = errors.New("platformstore: email belongs to another account")
)

// EmailAddRequest is AddMyEmail's write.
type EmailAddRequest struct {
	UserID int64
	// Email is the normalized new address.
	Email string
	Now   time.Time
	// MaxPerHour caps add-email letters per address in EmailAddLetterWindow.
	MaxPerHour int
	// Letter builds the token (code hash bound to the user) and the letter; its Purpose and
	// Template are set here.
	Letter MakeLetter
}

// RequestEmailAdd queues an add-email code for the locked account, to the new address. It reports
// whether a letter was queued: false (no error) when the address belongs to another account, any
// status, or its hourly cap is reached, so the answer never tells which. A newer request retires the
// account's earlier unused codes. ErrEmailPresent when the account has an email.
func (s *Store) RequestEmailAdd(ctx context.Context, r EmailAddRequest) (bool, error) {
	now := r.Now.UTC().Truncate(time.Millisecond)
	if r.Letter == nil || r.Email == "" || r.MaxPerHour <= 0 {
		return false, fmt.Errorf("platformstore: email add: bad request")
	}
	sent := false
	// READ COMMITTED with the address's lock row: the count after the lock sees every letter the
	// requests ahead committed, so accounts racing for one address never pass the cap together.
	err := s.inTxFresh(ctx, func(tx *sqlx.Tx) error {
		u, err := lockUserByID(ctx, tx, r.UserID)
		if err != nil {
			return err
		}
		if u.Status != UserActive {
			return ErrUserNotFound
		}
		if u.Email.Valid && u.Email.String != "" {
			return ErrEmailPresent
		}
		held, err := emailHeldTx(ctx, tx, r.Email, 0)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
		if _, err := lockAuthAttemptBlockedTx(ctx, tx, emailAddCapKey(r.Email), now); err != nil {
			return err
		}
		var n int
		if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM platform_email
WHERE to_email = ? AND template = 'email_add' AND created_at > ?`, r.Email, now.Add(-EmailAddLetterWindow)); err != nil {
			return fmt.Errorf("platformstore: email add: count letters: %w", err)
		}
		if n >= r.MaxPerHour {
			return nil
		}
		tok, l, err := r.Letter(u.ID, nil)
		if err != nil {
			return err
		}
		tok.Purpose, tok.TeamID = PurposeEmailAdd, 0
		if err := insertTokenTx(ctx, tx, u.ID, tok, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE email_token SET email = ? WHERE token_hash = ? AND user_id = ?`,
			r.Email, tok.TokenHash, u.ID); err != nil {
			return fmt.Errorf("platformstore: email add: token address: %w", err)
		}
		l.To, l.Template, l.TeamID, l.InviteID = r.Email, PurposeEmailAdd, 0, 0
		if err := insertLetterTx(ctx, tx, l, now); err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
}

// emailAddCapKey is the auth_attempt row RequestEmailAdd locks per address before it counts the
// address's add-email letters: every request for one address queues on it, whichever account sends
// it (each request locks its own account first). The row is only a lock: nothing records on it, so
// it never blocks, and the attempt cleanup may drop it (the next request seeds it again).
func emailAddCapKey(email string) string {
	h := sha256.Sum256([]byte("email_add_cap\x00" + email))
	return hex.EncodeToString(h[:])
}

// EmailAddConfirm is ConfirmMyEmail's check: the typed code against the account's newest live
// add-email letter.
type EmailAddConfirm struct {
	UserID     int64
	Now        time.Time
	AttemptKey string
	Policy     AuthAttemptPolicy
	// Match compares the typed code with a stored hash bound to userID; called with (0, "") when
	// there is nothing to compare, so every path costs one HMAC.
	Match func(userID int64, storedHash string) bool
}

// ConfirmEmailAdd checks the typed code and, when it is right, sets the letter's address as the
// account's confirmed email in the same transaction and returns it. A wrong code counts against the
// attempt key and answers ErrTokenInvalid; a right code for an address another account took
// meanwhile spends the letter and answers ErrEmailTaken. ErrEmailPresent when the account has an
// email already.
func (s *Store) ConfirmEmailAdd(ctx context.Context, c EmailAddConfirm) (string, error) {
	if err := validAttempt(c.AttemptKey, c.Policy); err != nil {
		return "", err
	}
	now := c.Now.UTC().Truncate(time.Millisecond)
	wrong, taken := false, false
	email := ""
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		blocked, err := lockAuthAttemptBlockedTx(ctx, tx, c.AttemptKey, now)
		if err != nil {
			return err
		}
		if blocked {
			c.Match(0, "")
			return ErrTokenInvalid
		}
		u, err := lockUserByID(ctx, tx, c.UserID)
		if err != nil {
			c.Match(0, "")
			return err
		}
		if u.Status != UserActive {
			c.Match(0, "")
			return ErrUserNotFound
		}
		if u.Email.Valid && u.Email.String != "" {
			c.Match(0, "")
			return ErrEmailPresent
		}
		var t struct {
			ID       int64          `db:"id"`
			CodeHash sql.NullString `db:"code_hash"`
			Email    sql.NullString `db:"email"`
		}
		err = tx.GetContext(ctx, &t, `SELECT id, code_hash, email FROM email_token
WHERE user_id = ? AND purpose = 'email_add' AND used_at IS NULL AND expires_at > ? AND code_hash IS NOT NULL
ORDER BY id DESC LIMIT 1 FOR UPDATE`, u.ID, now)
		found := err == nil
		if err != nil && !isNoRows(err) {
			return fmt.Errorf("platformstore: email add: lock code: %w", err)
		}
		if found && t.Email.Valid && t.Email.String != "" && c.Match(u.ID, t.CodeHash.String) {
			if err := consumeTx(ctx, tx, t.ID, now); err != nil {
				return err
			}
			if err := clearAuthAttemptTx(ctx, tx, c.AttemptKey); err != nil {
				return err
			}
			if err := clearCodeFailuresTx(ctx, tx, u.ID); err != nil {
				return err
			}
			held, err := emailHeldTx(ctx, tx, t.Email.String, u.ID)
			if err != nil {
				return err
			}
			if held {
				taken = true
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET email = ?, email_verified_at = ? WHERE id = ?`,
				t.Email.String, now, u.ID); err != nil {
				if dupKey(err, "uq_platform_user_email") {
					taken = true
					return nil
				}
				return fmt.Errorf("platformstore: email add: set email: %w", err)
			}
			email = t.Email.String
			return nil
		}
		if !found {
			c.Match(0, "")
		}
		if _, err := recordAuthFailureTx(ctx, tx, c.AttemptKey, now, c.Policy); err != nil {
			return err
		}
		wrong = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if wrong {
		if err := cleanAuthAttempts(ctx, s.db, now); err != nil {
			return "", err
		}
		return "", ErrTokenInvalid
	}
	if taken {
		return "", ErrEmailTaken
	}
	return email, nil
}

// emailHeldTx reports whether an account other than except holds the address (any status: a
// deleted account keeps its email for its restore window, a pending sign-up for its confirm).
func emailHeldTx(ctx context.Context, tx *sqlx.Tx, email string, except int64) (bool, error) {
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM platform_user WHERE email = ? AND id <> ?`, email, except); err != nil {
		return false, fmt.Errorf("platformstore: email held: %w", err)
	}
	return n > 0, nil
}
