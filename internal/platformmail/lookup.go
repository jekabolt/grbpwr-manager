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

const (
	lookupEvery   = time.Minute      // how often the letters without an outcome are read again
	lookupBatch   = 20               // letters queued per reading; one is asked about per tick
	lookupRead    = 500              // letters a reading looks at, newest first
	lookupWindow  = 24 * time.Hour   // an older letter is left as it is
	lookupPause   = 15 * time.Minute // after the provider throttled or failed
	lookupTimeout = 10 * time.Second
	lookupBody    = 1 << 20 // the provider's answer carries the letter itself; ours are a few KB
	// lookupNever: this letter is not asked about again.
	lookupNever = time.Duration(-1)
)

// lookupAges: a letter with no outcome is asked about when it is this old. The first is late
// enough for an event to have come by itself.
var lookupAges = []time.Duration{3 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 23 * time.Hour}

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

// lookupState is the lookup's memory. It lives in the worker's loop goroutine and is lost on a
// restart: every letter is then asked about once more, which the batch and the tick still bound.
type lookupState struct {
	queue   []lookupRow
	readAt  time.Time
	nextAge map[int64]time.Duration // letter → the age it is asked about next; absent = lookupAges[0]
	pauseTo time.Time
	off     bool
}

type lookupRow struct {
	ID         int64   `db:"id"`
	ProviderID string  `db:"provider_id"`
	To         string  `db:"to_email"`
	Delivery   *string `db:"delivery"`
	// AgeUS is the letter's age at reading time in microseconds (now − sent_at, by the database).
	AgeUS int64 `db:"age_us"`
}

// nextLookupAge is the first age of lookupAges after age, or lookupNever.
func nextLookupAge(age time.Duration) time.Duration {
	for _, a := range lookupAges {
		if a > age {
			return a
		}
	}
	return lookupNever
}

// classifyLastEvent maps the provider's last event of a letter to an outcome, as classify does for
// an event; ok=false while there is none yet (sent, queued, scheduled) and for a state this install
// does not read. The lookup does not say which kind of bounce it was, so a bounce is recorded on
// the letter (it did not reach the inbox, and no event said it was a soft one) but the address is
// not put on the list: only an event's permanent bounce, or the provider's own refusal, does that.
func classifyLastEvent(last string) (delivery, reason string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(last)) {
	case "delivered", "opened", "clicked":
		return DeliveryDelivered, "", true
	case "delivery_delayed":
		return DeliveryDelayed, "", true
	case "bounced":
		return DeliveryBounced, "", true
	case "suppressed":
		return DeliveryBounced, ReasonBounce, true
	case "complained":
		return DeliveryComplained, ReasonComplaint, true
	case "failed":
		return DeliveryFailed, "", true
	}
	return "", "", false
}

// lookupOne asks the provider about one sent invite letter that has no outcome yet and records
// what it answers. changed reports whether an outcome was written. It does nothing when the
// sender cannot be asked, the mailer is off, the provider's key cannot read letters, or the
// provider failed a moment ago. Called from the loop only.
func (w *Worker) lookupOne(ctx context.Context) (changed bool, err error) {
	lk, ok := w.sender.(DeliveryLookup)
	if !ok || !w.canSend() || w.lookup.off {
		return false, nil
	}
	now := w.clock()
	if now.Before(w.lookup.pauseTo) {
		return false, nil
	}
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
	r := w.lookup.queue[0]
	w.lookup.queue = w.lookup.queue[1:]
	age := time.Duration(r.AgeUS)*time.Microsecond + now.Sub(w.lookup.readAt)

	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	st, err := lk.LastEvent(lctx, r.ProviderID)
	cancel()
	switch {
	case errors.Is(err, ErrLookupDenied):
		w.lookup.off, w.lookup.queue = true, nil
		slog.Default().WarnContext(ctx, "platformmail: the provider key cannot read letters; delivery is recorded from events only")
		return false, nil
	case errors.Is(err, ErrLookupUnknown):
		w.lookup.nextAge[r.ID] = lookupNever
		return false, nil
	case err != nil:
		// Throttled, down or unreachable: leave the provider alone for a while. The letter is
		// asked about again after the pause.
		w.lookup.pauseTo, w.lookup.queue = now.Add(lookupPause), nil
		return false, fmt.Errorf("platformmail: delivery lookup: %w", err)
	}
	w.lookup.nextAge[r.ID] = nextLookupAge(age)
	delivery, reason, ok := classifyLastEvent(st.LastEvent)
	if !ok {
		return false, nil
	}
	if len(st.To) > 0 && !recipientMatches(r.To, st.To) {
		// Not this letter's address: the id does not name our letter. Never judged by it.
		w.lookup.nextAge[r.ID] = lookupNever
		return false, nil
	}
	if r.Delivery != nil && *r.Delivery == delivery {
		return false, nil // still delayed
	}
	// Only a letter that still has no outcome is written: an event that came while the provider
	// was being asked knows more (the kind of bounce) and stays.
	res, err := w.db.ExecContext(ctx, `UPDATE platform_email SET delivery = ?, delivery_at = ?
WHERE id = ? AND (delivery IS NULL OR delivery = 'delayed')`, delivery, now, r.ID)
	if err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if reason != "" {
		if err := suppress(ctx, w.db, r.To, reason, now, r.ID); err != nil {
			return true, err
		}
	}
	return true, nil
}

// readLookups queues the invite letters that are due: sent, with the provider's id, inside the
// window, without an outcome (or only «delayed»), and old enough for their next asking. Newest
// first: a fresh invite is the one somebody is looking at.
func (w *Worker) readLookups(ctx context.Context, now time.Time) error {
	w.lookup.readAt = now
	if w.lookup.nextAge == nil {
		w.lookup.nextAge = map[int64]time.Duration{}
	}
	var rows []lookupRow
	if err := w.db.SelectContext(ctx, &rows, `SELECT id, provider_id, to_email, delivery,
  TIMESTAMPDIFF(MICROSECOND, sent_at, ?) AS age_us
FROM platform_email
WHERE template = 'invite' AND created_at > ? AND status = 'sent' AND provider_id IS NOT NULL AND provider_id <> ''
  AND (delivery IS NULL OR delivery = 'delayed') AND sent_at > ? AND sent_at <= ?
ORDER BY sent_at DESC, id DESC LIMIT ?`, now, now.Add(-lookupWindow-time.Hour), now.Add(-lookupWindow), now.Add(-lookupAges[0]), lookupRead); err != nil {
		return fmt.Errorf("platformmail: read letters without an outcome: %w", err)
	}
	seen := make(map[int64]struct{}, len(rows))
	for _, r := range rows {
		seen[r.ID] = struct{}{}
		next, asked := w.lookup.nextAge[r.ID]
		if !asked {
			next = lookupAges[0]
		}
		if next == lookupNever || time.Duration(r.AgeUS)*time.Microsecond < next || len(w.lookup.queue) >= lookupBatch {
			continue
		}
		w.lookup.queue = append(w.lookup.queue, r)
	}
	// A letter that got its outcome or left the window is forgotten.
	for id := range w.lookup.nextAge {
		if _, ok := seen[id]; !ok {
			delete(w.lookup.nextAge, id)
		}
	}
	return nil
}

// suppress puts an address on the list. A complaint outranks a bounce; the first time stays.
func suppress(ctx context.Context, db *sqlx.DB, email, reason string, at time.Time, letter int64) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO platform_mail_suppression (email, reason, first_at, last_at, events)
VALUES (?, ?, ?, ?, 1)
ON DUPLICATE KEY UPDATE events = events + 1, last_at = GREATEST(last_at, VALUES(last_at)),
  reason = IF(VALUES(reason) = 'complaint', 'complaint', reason)`, email, reason, at, at); err != nil {
		return fmt.Errorf("suppress: %w", err)
	}
	slog.Default().InfoContext(ctx, "platformmail: address suppressed", slog.String("reason", reason), slog.Int64("letter", letter))
	return nil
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
