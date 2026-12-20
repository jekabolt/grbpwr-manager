package platformstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Letter is one platform email (verify / invite / reset / restore / account_deleted). The mail
// worker renders Template with the other fields and sends it to To. Until and Deleted are dates for
// the account letters: the end of the restore window and when the account was deleted (only the
// restore letter a sign-up asked for carries Deleted).
type Letter struct {
	To, Template, Link, Code, TeamName, Slug, From string
	Until, Deleted                                 time.Time
	// TeamID, InviteID: set on invite letters (X6: per-team cap, the invite's own delivery state).
	// A join_code also carries TeamID for outbox attribution, but never in its email_token row.
	TeamID, InviteID int64
}

type letterPayload struct {
	Link     string     `json:"link,omitempty"`
	Code     string     `json:"code,omitempty"`
	TeamName string     `json:"team_name,omitempty"`
	Slug     string     `json:"slug,omitempty"`
	From     string     `json:"from,omitempty"`
	Until    *time.Time `json:"until,omitempty"`
	Deleted  *time.Time `json:"deleted,omitempty"`
}

// payloadOf is the outbox payload of a letter.
func payloadOf(l Letter) letterPayload {
	p := letterPayload{Link: l.Link, Code: l.Code, TeamName: l.TeamName, Slug: l.Slug, From: l.From}
	if !l.Until.IsZero() {
		t := l.Until.UTC()
		p.Until = &t
	}
	if !l.Deleted.IsZero() {
		t := l.Deleted.UTC()
		p.Deleted = &t
	}
	return p
}

// EnqueueLetter queues the letter as pending in platform_email.
func (s *Store) EnqueueLetter(ctx context.Context, l Letter) error {
	to := strings.TrimSpace(l.To)
	if to == "" || !strings.Contains(to, "@") || len(to) > 254 {
		return fmt.Errorf("platformstore: letter: bad recipient")
	}
	switch l.Template {
	case "verify", "join_code", "invite", "reset":
	default:
		return fmt.Errorf("platformstore: letter: unknown template %q", l.Template)
	}
	payload, err := json.Marshal(payloadOf(l))
	if err != nil {
		return fmt.Errorf("platformstore: letter payload: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO platform_email (to_email, template, payload, status, created_at)
VALUES (?, ?, ?, 'pending', UTC_TIMESTAMP(3))`, to, l.Template, string(payload)); err != nil {
		return fmt.Errorf("platformstore: enqueue letter: %w", err)
	}
	return nil
}

// taskLetterTemplate reports the outbox kinds EnqueueTaskLetter writes.
func taskLetterTemplate(t string) bool { return t == "task_digest" || t == "task_due" }

// EnqueueTaskLetter queues a task letter (digest or due reminder) of one team. payload is the
// rendered-ready JSON the mail worker reads (platformmail.Payload).
func (s *Store) EnqueueTaskLetter(ctx context.Context, teamID int64, to, template string, payload []byte) error {
	to = strings.TrimSpace(to)
	if to == "" || !strings.Contains(to, "@") || len(to) > 254 {
		return fmt.Errorf("platformstore: task letter: bad recipient")
	}
	if !taskLetterTemplate(template) {
		return fmt.Errorf("platformstore: task letter: unknown template %q", template)
	}
	if teamID <= 0 || !json.Valid(payload) {
		return fmt.Errorf("platformstore: task letter: bad team or payload")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO platform_email (to_email, template, payload, status, created_at, team_id)
VALUES (?, ?, ?, 'pending', UTC_TIMESTAMP(3), ?)`, to, template, string(payload), teamID); err != nil {
		return fmt.Errorf("platformstore: enqueue task letter: %w", err)
	}
	return nil
}

// MemberEmails maps the handles of a team's active members with a confirmed address to that
// address. Handles that are not such members are left out.
func (s *Store) MemberEmails(ctx context.Context, teamID int64, handles []string) (map[string]string, error) {
	out := map[string]string{}
	if len(handles) == 0 {
		return out, nil
	}
	q, args, err := sqlx.In(`SELECT u.handle, u.email FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = ? AND m.status = 'active' AND u.status = 'active' AND u.email IS NOT NULL
  AND u.email_verified_at IS NOT NULL AND u.handle IN (?)`, teamID, handles)
	if err != nil {
		return nil, fmt.Errorf("platformstore: member emails: %w", err)
	}
	var rows []struct {
		Handle string `db:"handle"`
		Email  string `db:"email"`
	}
	if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
		return nil, fmt.Errorf("platformstore: member emails: %w", err)
	}
	for _, r := range rows {
		out[r.Handle] = r.Email
	}
	return out, nil
}

// QueuePasswordChangedLetter queues the «password changed» letter to the account's address in the
// same outbox and under the same per-address hourly cap as the reset and sign-in letters
// (lettersSinceTx: maxPerHour, the reset path's MaxLettersPerEmailHr). It never takes a reset
// letter's place: resetRoomTx counts reset letters only. It reports whether one was queued; an
// account without an address, or past the cap, gets none.
func (s *Store) QueuePasswordChangedLetter(ctx context.Context, userID int64, link string, now time.Time, maxPerHour int) (bool, error) {
	sent := false
	err := s.inTxFresh(ctx, func(tx *sqlx.Tx) error {
		sent = false
		u, err := lockUserByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if !u.Email.Valid || u.Email.String == "" {
			return nil
		}
		n, err := lettersSinceTx(ctx, tx, u.Email.String, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if n >= maxPerHour {
			return nil
		}
		if err := insertLetterTx(ctx, tx, Letter{To: u.Email.String, Template: "password_changed", Link: link}, now); err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
}
