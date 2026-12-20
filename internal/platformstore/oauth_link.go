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

// Google connect and disconnect from the profile (P0 §3.7).

// LinkTicketTTL is how long a Google-connect ticket lives: the page form-POSTs it at once.
const LinkTicketTTL = 2 * time.Minute

// Google connect refusals. The caller maps each to its fixed key; nothing reaches a client as text.
var (
	// ErrAlreadyLinked: the account has a Google identity already.
	ErrAlreadyLinked = errors.New("platformstore: google already connected")
	// ErrLinkTaken: this Google account is connected to another account.
	ErrLinkTaken = errors.New("platformstore: google account connected elsewhere")
	// ErrOnlySignIn: Google is the account's only way in (no password, no other identity).
	ErrOnlySignIn = errors.New("platformstore: google is the only way in")
)

// CreateLinkTicket stores a Google-connect ticket (hex sha256 of the secret the page holds) for an
// active account without a Google identity, started by its session sid (the connect completes only
// while that session is live: CompleteGoogleLink) and bound to the team host it returns to ("" = the
// root host), live for LinkTicketTTL. ErrAlreadyLinked when the account has Google; ErrUserNotFound
// when it is missing, not active or an operator's. Tickets dead for an hour are cleared first.
func (s *Store) CreateLinkTicket(ctx context.Context, ticketHash string, userID int64, sid, returnSlug string, now time.Time) error {
	now = now.UTC()
	switch {
	case len(ticketHash) != 64 || userID <= 0 || sid == "" || len(sid) > 32:
		return errors.New("platformstore: a link ticket needs a hash, an account and its session")
	case len(returnSlug) > 63:
		return errors.New("platformstore: return slug too long")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM oauth_link_ticket WHERE expires_at < ? LIMIT 500`, now.Add(-time.Hour)); err != nil {
		return fmt.Errorf("platformstore: clear old link tickets: %w", err)
	}
	u, err := s.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if u.Status != UserActive || u.IsOperator {
		return ErrUserNotFound
	}
	var google int
	if err := s.db.GetContext(ctx, &google, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ? AND provider = 'google'`,
		userID); err != nil {
		return fmt.Errorf("platformstore: link ticket: identities: %w", err)
	}
	if google > 0 {
		return ErrAlreadyLinked
	}
	var slug any
	if returnSlug != "" {
		slug = returnSlug
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO oauth_link_ticket (ticket_hash, user_id, sid, return_slug, expires_at, created_at)
VALUES (?, ?, ?, ?, ?, ?)`, ticketHash, userID, sid, slug, now.Add(LinkTicketTTL), now); err != nil {
		return fmt.Errorf("platformstore: insert link ticket: %w", err)
	}
	return nil
}

// LinkTicket is a spent Google-connect ticket: the account it connects, the session that started it
// ("" for a ticket from before 0024) and the team host it returns to ("" = the root host).
type LinkTicket struct {
	UserID     int64
	SID        string
	ReturnSlug string
}

// ConsumeLinkTicket spends a live ticket in one statement and returns whom it connects, from which
// session, and where it returns. Unknown, spent and expired are one answer: ErrTokenInvalid.
func (s *Store) ConsumeLinkTicket(ctx context.Context, ticketHash string, now time.Time) (LinkTicket, error) {
	now = now.UTC()
	if len(ticketHash) != 64 {
		return LinkTicket{}, ErrTokenInvalid
	}
	r, err := s.db.ExecContext(ctx, `UPDATE oauth_link_ticket SET used_at = ?
WHERE ticket_hash = ? AND used_at IS NULL AND expires_at > ?`, now, ticketHash, now)
	if err != nil {
		return LinkTicket{}, fmt.Errorf("platformstore: consume link ticket: %w", err)
	}
	if n, err := r.RowsAffected(); err != nil {
		return LinkTicket{}, fmt.Errorf("platformstore: consume link ticket: %w", err)
	} else if n == 0 {
		return LinkTicket{}, ErrTokenInvalid
	}
	var row struct {
		UserID     int64          `db:"user_id"`
		SID        sql.NullString `db:"sid"`
		ReturnSlug sql.NullString `db:"return_slug"`
	}
	if err := s.db.GetContext(ctx, &row, `SELECT user_id, sid, return_slug FROM oauth_link_ticket WHERE ticket_hash = ?`,
		ticketHash); err != nil {
		if isNoRows(err) {
			return LinkTicket{}, ErrTokenInvalid
		}
		return LinkTicket{}, fmt.Errorf("platformstore: read link ticket: %w", err)
	}
	return LinkTicket{UserID: row.UserID, SID: row.SID.String, ReturnSlug: row.ReturnSlug.String}, nil
}

// CompleteGoogleLink connects a verified Google identity to the account a link flow named, in one
// transaction that holds the account FOR UPDATE (P0 §8; a password change, a reset, a log out, a
// sign-out of the other devices and a disconnect all take it too):
//
//   - the account is missing, not active, an operator's, or its password changed at or after
//     startedAt (the flow's start; the change ended it) → ErrTokenInvalid;
//   - the session sid that started the flow is revoked (its device logged out or signed out from
//     another one, at any step of the flow: before or after its state was stored or spent), or the
//     flow names none (started before 0024) → ErrTokenInvalid;
//   - a team owner set the account's password and no reset by letter or code followed — the mark,
//     or with no email its trail after the person's own change (password_set_at) →
//     ErrResetPasswordFirst;
//   - the subject is this account's already → nil (nothing written); another account's → ErrLinkTaken;
//   - the account has another Google identity → ErrAlreadyLinked;
//   - an empty email, or one Google does not verify and vouch for (Gmail / Workspace) →
//     ErrProviderUnverified;
//   - else the identity is inserted. A concurrent insert of the same subject is retried once and
//     then answered by the rules above.
func (s *Store) CompleteGoogleLink(ctx context.Context, userID int64, sid string, in ProviderSignIn, startedAt, now time.Time) error {
	if in.Provider != ProviderGoogle || in.Subject == "" || len(in.Subject) > 255 || userID <= 0 {
		return errors.New("platformstore: a google link needs an account and a subject")
	}
	if sid == "" {
		return ErrTokenInvalid
	}
	err := s.completeGoogleLink(ctx, userID, sid, in, startedAt.UTC(), now.UTC())
	if errors.Is(err, errIdentityRace) {
		err = s.completeGoogleLink(ctx, userID, sid, in, startedAt.UTC(), now.UTC())
	}
	if errors.Is(err, errIdentityRace) {
		return fmt.Errorf("platformstore: link race did not settle: %w", err)
	}
	return err
}

func (s *Store) completeGoogleLink(ctx context.Context, userID int64, sid string, in ProviderSignIn, startedAt, now time.Time) error {
	return s.inTx(ctx, func(tx *sqlx.Tx) error {
		u, err := lockUserByID(ctx, tx, userID)
		if errors.Is(err, ErrUserNotFound) {
			return ErrTokenInvalid
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive || u.IsOperator {
			return ErrTokenInvalid
		}
		// A Google identity outlives a reset by letter: linked under a password a team owner set, it
		// could be that owner's.
		if err := teamSetElsewhere(u, 0); err != nil {
			return err
		}
		// The mark lifted by an own change with no email leaves its trail (ChangePassword): the owner who
		// knew the set password may have made that change, and an identity linked now would let them in
		// quietly after their next set. Only a reset by letter clears the trail (resetTx). With an email
		// the trail never outlives the mark, so this refuses nothing the mark does not.
		var trail bool
		if err := tx.GetContext(ctx, &trail, `SELECT password_set_at IS NOT NULL FROM platform_user WHERE id = ?`, userID); err != nil {
			return fmt.Errorf("platformstore: link: password set trail: %w", err)
		}
		if trail {
			return ErrResetPasswordFirst
		}
		var changed sql.NullTime
		if err := tx.GetContext(ctx, &changed, `SELECT password_changed_at FROM platform_user WHERE id = ?`, userID); err != nil {
			return fmt.Errorf("platformstore: link: password changed: %w", err)
		}
		if changed.Valid && !changed.Time.Before(startedAt) {
			return ErrTokenInvalid
		}
		// Read under the account lock, which every log out holds while it revokes: a log out either
		// committed first (revoked here) or waits for this connect to commit.
		var live []string
		if err := tx.SelectContext(ctx, &live, `SELECT sid FROM user_session
WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`, sid, userID); err != nil {
			return fmt.Errorf("platformstore: link: session: %w", err)
		}
		if len(live) == 0 {
			return ErrTokenInvalid
		}
		var known []struct {
			UserID  int64  `db:"user_id"`
			Subject string `db:"subject"`
		}
		if err := tx.SelectContext(ctx, &known, `SELECT user_id, subject FROM platform_identity WHERE provider = 'google' AND subject = ?`,
			in.Subject); err != nil {
			return fmt.Errorf("platformstore: link: find identity: %w", err)
		}
		for _, k := range known {
			if k.Subject != in.Subject {
				continue
			}
			if k.UserID == userID {
				return nil
			}
			return ErrLinkTaken
		}
		var google int
		if err := tx.GetContext(ctx, &google, `SELECT COUNT(*) FROM platform_identity WHERE user_id = ? AND provider = 'google'`,
			userID); err != nil {
			return fmt.Errorf("platformstore: link: identities: %w", err)
		}
		if google > 0 {
			return ErrAlreadyLinked
		}
		if strings.TrimSpace(in.Email) == "" || !in.EmailVerified || !in.EmailAuthoritative {
			return ErrProviderUnverified
		}
		return insertIdentityTx(ctx, tx, userID, in, now)
	})
}

// UnlinkGoogle removes the account's Google identities, sessions untouched, in one transaction
// holding the account FOR UPDATE: refused with ErrOnlySignIn when the account has no password its
// owner can type and no other identity. removed is how many went (0: none was connected).
// ErrUserNotFound when the account is missing or not active.
func (s *Store) UnlinkGoogle(ctx context.Context, userID int64) (removed int64, err error) {
	if userID <= 0 {
		return 0, ErrUserNotFound
	}
	err = s.inTx(ctx, func(tx *sqlx.Tx) error {
		u, err := lockUserByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if u.Status != UserActive {
			return ErrUserNotFound
		}
		var counts struct {
			Google int `db:"google"`
			Other  int `db:"other"`
		}
		if err := tx.GetContext(ctx, &counts, `SELECT COALESCE(SUM(provider = 'google'), 0) AS google,
COALESCE(SUM(provider <> 'google'), 0) AS other FROM platform_identity WHERE user_id = ?`, userID); err != nil {
			return fmt.Errorf("platformstore: unlink: identities: %w", err)
		}
		if counts.Google == 0 {
			removed = 0
			return nil
		}
		set, err := passwordSet(ctx, tx, u.ID, u.PasswordHash)
		if err != nil {
			return err
		}
		if !set && counts.Other == 0 {
			return ErrOnlySignIn
		}
		r, err := tx.ExecContext(ctx, `DELETE FROM platform_identity WHERE user_id = ? AND provider = 'google'`, userID)
		if err != nil {
			return fmt.Errorf("platformstore: unlink: %w", err)
		}
		removed, err = r.RowsAffected()
		if err != nil {
			return fmt.Errorf("platformstore: unlink: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// expireLinkFlowsTx ends every Google connect of the account in flight — its unused tickets and its
// unused link states — inside the caller's transaction, which holds the account FOR UPDATE: a
// password change, a reset, a claim, a deletion or a legacy log out leaves no half-started connect a
// stolen session could finish. A log out of devices ends only theirs: expireChainLinkFlowsTx.
func expireLinkFlowsTx(ctx context.Context, tx *sqlx.Tx, userID int64, now time.Time) error {
	now = now.UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_link_ticket SET used_at = ? WHERE user_id = ? AND used_at IS NULL`,
		now, userID); err != nil {
		return fmt.Errorf("platformstore: expire link tickets: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_state SET used_at = ? WHERE link_user_id = ? AND used_at IS NULL`,
		now, userID); err != nil {
		return fmt.Errorf("platformstore: expire link flows: %w", err)
	}
	return nil
}

// expireChainLinkFlowsTx ends the Google connects in flight that a session of the device chain
// started — the unused tickets by sid, the unused link states by link_sid (both written since 0024)
// — or, with others, those a session of any other chain of the account started: a log out of one
// device leaves a connect another device has in flight alone. A connect with no session recorded
// (before 0024) is left as it is: CompleteGoogleLink refuses it anyway. Inside the caller's
// transaction, which holds the account FOR UPDATE.
func expireChainLinkFlowsTx(ctx context.Context, tx *sqlx.Tx, userID int64, chain string, others bool, now time.Time) error {
	now = now.UTC()
	op := "="
	if others {
		op = "<>"
	}
	sessions := `SELECT s.sid FROM user_session s WHERE s.user_id = ? AND COALESCE(s.parent_sid, s.sid) ` + op + ` ?`
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_link_ticket SET used_at = ?
WHERE user_id = ? AND used_at IS NULL AND sid IN (`+sessions+`)`, now, userID, userID, chain); err != nil {
		return fmt.Errorf("platformstore: expire device link tickets: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_state SET used_at = ?
WHERE link_user_id = ? AND used_at IS NULL AND link_sid IN (`+sessions+`)`, now, userID, userID, chain); err != nil {
		return fmt.Errorf("platformstore: expire device link flows: %w", err)
	}
	return nil
}
