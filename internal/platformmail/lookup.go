package platformmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// The delivery lookup is the fallback of the delivery events (events.go). An event tells this
// install what became of a letter; when the event never comes (the provider's webhook is not set
// up, a delivery was lost) an invite stays «sent» for ever and the people screen cannot say the
// letter did not arrive. So the worker asks the provider itself about the invite letters it sent
// that still have no outcome: one letter per tick, a few times over the letter's first day, and
// only where an event has not answered already.
//
// How many times a letter was asked about is kept in its row (platform_email.lookup_n) and taken
// with a compare-and-set before the provider is called, so several instances of the service, or
// one after a restart, ask about a letter once per step: five questions a letter at most, however
// many processes run.

const (
	lookupEvery   = time.Minute      // how often the due letters are read again
	lookupBatch   = 20               // due letters queued per reading; one is asked about per tick
	lookupWindow  = 24 * time.Hour   // an older letter is left as it is
	lookupPause   = 15 * time.Minute // after the provider throttled or failed
	lookupTimeout = 10 * time.Second
	lookupBody    = 1 << 20 // the provider's answer carries the letter itself; ours are a few KB
)

// lookupAges: a letter with no outcome is asked about when it is this old — step n at
// lookupAges[n]. The first is late enough for an event to have come by itself.
var lookupAges = []time.Duration{3 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 23 * time.Hour}

// lookupDueSQL is the age in microseconds at which a letter at step lookup_n is due.
var lookupDueSQL = func() string {
	var b strings.Builder
	b.WriteString("CASE lookup_n")
	for i, a := range lookupAges {
		fmt.Fprintf(&b, " WHEN %d THEN %d", i, a.Microseconds())
	}
	b.WriteString(" END")
	return b.String()
}()

// DeliveryLookup is a Sender that can also say what became of a letter it accepted.
type DeliveryLookup interface {
	LastEvent(ctx context.Context, providerID string) (LetterState, error)
}

// LetterState is the provider's own view of one accepted letter.
type LetterState struct {
	LastEvent string   // "delivered", "bounced", "sent", …
	To        []string // the letter's recipients as the provider has them
}

// ErrLookupDenied: the provider's key may send letters but not read them. The lookup turns itself
// off; delivery is then recorded from events alone.
var ErrLookupDenied = errors.New("platformmail: the provider key cannot read letters")

// ErrLookupUnknown: the provider has no letter with this id.
var ErrLookupUnknown = errors.New("platformmail: the provider does not know this letter")

// lookupState is what the loop goroutine keeps between ticks. None of it is the schedule: that is
// in the rows.
type lookupState struct {
	queue   []lookupRow
	readAt  time.Time
	pauseTo time.Time
	off     bool
}

type lookupRow struct {
	ID         int64   `db:"id"`
	ProviderID string  `db:"provider_id"`
	To         string  `db:"to_email"`
	Delivery   *string `db:"delivery"`
	Step       int     `db:"lookup_n"`
	// AgeUS is the letter's age at reading time in microseconds (now − sent_at, by the database).
	AgeUS int64 `db:"age_us"`
}

// lookupStep is the step a letter of this age stands at once it has just been asked about: the
// number of lookupAges it has passed. A letter first seen late (the service was down, the lookup
// is new) skips the questions it is too old for instead of being asked several times in a row.
func lookupStep(age time.Duration) int {
	n := 0
	for _, a := range lookupAges {
		if age >= a {
			n++
		}
	}
	return n
}

// classifyLastEvent maps the provider's last event of a letter to an outcome, as classify does for
// an event; ok=false while there is none yet (sent, queued, scheduled) and for a state this install
// does not read. The lookup does not say which kind of bounce it was, so a bounce is recorded as
// DeliveryUndelivered: the letter did not reach the inbox, the address is not put on the list, and
// an event that knows the kind replaces it. Only the provider's own refusal to send, or a
// complaint, lists the address.
func classifyLastEvent(last string) (delivery, reason string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(last)) {
	case "delivered", "opened", "clicked":
		return DeliveryDelivered, "", true
	case "delivery_delayed":
		return DeliveryDelayed, "", true
	case "bounced":
		return DeliveryUndelivered, "", true
	case "suppressed":
		return DeliveryBounced, ReasonBounce, true
	case "complained":
		return DeliveryComplained, ReasonComplaint, true
	case "failed":
		return DeliveryFailed, "", true
	}
	return "", "", false
}

// lookupOne asks the provider about one sent invite letter that is due and records what it
// answers. changed reports whether an outcome was written. It does nothing when the sender cannot
// be asked, the mailer is off, the provider's key cannot read letters, or the provider failed a
// moment ago. Called from the loop only.
func (w *Worker) lookupOne(ctx context.Context) (changed bool, err error) {
	lk, ok := w.sender.(DeliveryLookup)
	if !ok || !w.canSend() || w.lookup.off {
		return false, nil
	}
	now := w.clock()
	if now.Before(w.lookup.pauseTo) {
		return false, nil
	}
	var r lookupRow
	var age time.Duration
	for {
		if len(w.lookup.queue) == 0 {
			if !w.lookup.readAt.IsZero() && now.Sub(w.lookup.readAt) < lookupEvery {
				return false, nil
			}
			if err := w.readLookups(ctx, now); err != nil {
				return false, err
			}
			if len(w.lookup.queue) == 0 {
				return false, nil
			}
		}
		r = w.lookup.queue[0]
		w.lookup.queue = w.lookup.queue[1:]
		age = time.Duration(r.AgeUS)*time.Microsecond + now.Sub(w.lookup.readAt)
		// The question is taken before it is asked: of several instances reading the same
		// letters, one asks. A question lost to a crash right here is not asked again.
		mine, err := w.claimLookup(ctx, r, max(lookupStep(age), r.Step+1))
		if err != nil {
			return false, err
		}
		if mine {
			break
		}
	}

	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	st, err := lk.LastEvent(lctx, r.ProviderID)
	cancel()
	switch {
	case errors.Is(err, ErrLookupDenied):
		w.lookup.off, w.lookup.queue = true, nil
		slog.Default().WarnContext(ctx, "platformmail: the provider key cannot read letters; delivery is recorded from events only")
		return false, nil
	case errors.Is(err, ErrLookupUnknown):
		return false, w.endLookup(ctx, r.ID)
	case err != nil:
		// Throttled, down or unreachable: leave the provider alone for a while.
		w.lookup.pauseTo, w.lookup.queue = now.Add(lookupPause), nil
		return false, fmt.Errorf("platformmail: delivery lookup: %w", err)
	}
	delivery, reason, ok := classifyLastEvent(st.LastEvent)
	if !ok {
		return false, nil
	}
	if !recipientMatches(r.To, st.To) {
		// The answer does not name this letter's address (or names none): the letter and its
		// address are never judged by it.
		return false, w.endLookup(ctx, r.ID)
	}
	if r.Delivery != nil && *r.Delivery == delivery {
		return false, nil // still delayed
	}
	return w.recordLookup(ctx, r, delivery, reason, now)
}

// recordLookup writes a looked-up outcome, and the address onto the list with it, in one
// transaction. Only a letter that still has no outcome is written: an event that came while the
// provider was being asked knows more (the kind of bounce) and stays.
func (w *Worker) recordLookup(ctx context.Context, r lookupRow, delivery, reason string, now time.Time) (bool, error) {
	tx, err := w.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE platform_email SET delivery = ?, delivery_at = ?
WHERE id = ? AND (delivery IS NULL OR delivery = 'delayed')`, delivery, now, r.ID)
	if err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if reason != "" {
		if err := suppress(ctx, tx, r.To, reason, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	if reason != "" {
		logSuppressed(ctx, reason, r.ID)
	}
	return true, nil
}

// claimLookup moves the letter from the step it was read at to step, if nothing changed it since.
func (w *Worker) claimLookup(ctx context.Context, r lookupRow, step int) (bool, error) {
	res, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_n = ?
WHERE id = ? AND lookup_n = ? AND status = 'sent' AND (delivery IS NULL OR delivery = 'delayed')`, min(step, len(lookupAges)), r.ID, r.Step)
	if err != nil {
		return false, fmt.Errorf("platformmail: take a delivery lookup: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// endLookup: this letter is not asked about again.
func (w *Worker) endLookup(ctx context.Context, id int64) error {
	if _, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_n = ? WHERE id = ?`, len(lookupAges), id); err != nil {
		return fmt.Errorf("platformmail: end a delivery lookup: %w", err)
	}
	return nil
}

// readLookups queues the invite letters that are due: sent, with the provider's id, inside the
// window, without an outcome (or only «delayed»), and old enough for the step they stand at.
// Newest first: a fresh invite is the one somebody is looking at; a due letter that did not fit
// stays due for the next reading.
//
// created_at bounds the read through idx_platform_email_template_created: a letter is sent before
// its kind's expiry or not at all, so a letter sent inside the window was queued no earlier than
// the window plus that expiry ago.
func (w *Worker) readLookups(ctx context.Context, now time.Time) error {
	w.lookup.readAt = now
	return w.db.SelectContext(ctx, &w.lookup.queue, `SELECT id, provider_id, to_email, delivery, lookup_n,
  TIMESTAMPDIFF(MICROSECOND, sent_at, ?) AS age_us
FROM platform_email
WHERE template = 'invite' AND created_at > ? AND status = 'sent' AND provider_id IS NOT NULL AND provider_id <> ''
  AND (delivery IS NULL OR delivery = 'delayed') AND sent_at > ? AND lookup_n < ?
  AND TIMESTAMPDIFF(MICROSECOND, sent_at, ?) >= `+lookupDueSQL+`
ORDER BY sent_at DESC, id DESC LIMIT ?`,
		now, now.Add(-lookupWindow-letterTable[KindInvite].expiry), now.Add(-lookupWindow), len(lookupAges), now, lookupBatch)
}

// suppress puts an address on the list. A complaint outranks a bounce; the first time stays.
func suppress(ctx context.Context, db sqlx.ExecerContext, email, reason string, at time.Time) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO platform_mail_suppression (email, reason, first_at, last_at, events)
VALUES (?, ?, ?, ?, 1)
ON DUPLICATE KEY UPDATE events = events + 1, last_at = GREATEST(last_at, VALUES(last_at)),
  reason = IF(VALUES(reason) = 'complaint', 'complaint', reason)`, email, reason, at, at); err != nil {
		return fmt.Errorf("suppress: %w", err)
	}
	return nil
}

func logSuppressed(ctx context.Context, reason string, letter int64) {
	slog.Default().InfoContext(ctx, "platformmail: address suppressed", slog.String("reason", reason), slog.Int64("letter", letter))
}

// LastEvent asks Resend what became of a letter it accepted (GET /emails/{id}). The answer carries
// the letter's body, so nothing of it but the two fields read here leaves this function: not in an
// error, not in a log.
func (s *resendSender) LastEvent(ctx context.Context, providerID string) (LetterState, error) {
	resp, err := s.cli.GetEmailsEmailId(ctx, providerID)
	if err != nil {
		return LetterState{}, fmt.Errorf("platformmail: lookup: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, lookupBody))
		_ = resp.Body.Close()
	}()
	switch resp.StatusCode {
	case http.StatusOK:
		var e struct {
			LastEvent string   `json:"last_event"`
			To        []string `json:"to"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, lookupBody)).Decode(&e); err != nil {
			return LetterState{}, errors.New("platformmail: lookup: unreadable answer")
		}
		return LetterState{LastEvent: e.LastEvent, To: e.To}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return LetterState{}, ErrLookupDenied
	case http.StatusNotFound:
		return LetterState{}, ErrLookupUnknown
	}
	return LetterState{}, fmt.Errorf("platformmail: lookup: provider answered %d", resp.StatusCode)
}
