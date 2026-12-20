package platformmail

import (
	"context"
	"database/sql"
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
// The schedule is in the letter's row, not in a process:
//
//   - platform_email.lookup_at is when the letter is asked about next, NULL once it never is again.
//     The send sets it; the lookup reads the due rows by its index and nothing else.
//   - Asking takes the row first by moving lookup_at a lease ahead, so of several instances one
//     asks. The question is counted (lookup_n) only once the provider has answered it: a provider
//     that failed, or a process that died while asking, leaves the same question to be asked again
//     when the lease runs out. A letter is answered about lookupAges times at most.
//
// Nothing is asked for lookupWarmup after the process starts (see there).

const (
	lookupEvery   = time.Minute      // how often the due letters are read again
	lookupBatch   = 20               // due letters queued per reading; one is asked about per tick
	lookupWindow  = 24 * time.Hour   // an older letter is left as it is
	lookupLease   = 2 * time.Minute  // how long a letter being asked about is kept from the others
	lookupPause   = 15 * time.Minute // after the provider throttled or failed
	lookupTimeout = 10 * time.Second
	lookupBody    = 1 << 20 // the provider's answer carries the letter itself; ours are a few KB

	// lookupWarmup: a process asks nothing for this long after it starts. The lookup writes an
	// outcome and an event writes one too; both do it under a row lock (Apply), but a build older
	// than the lookup applied events without one and could write a stale «delivered» over the
	// lookup's outcome. During a rollout such a build still runs beside this one for a minute or
	// two; by the end of the warm-up it is gone.
	lookupWarmup = 10 * time.Minute
	// lookupEnrollEvery: how often letters that were sent without a lookup_at are given one — the
	// letters of a build older than the lookup, which sends without it.
	lookupEnrollEvery = time.Hour
)

// lookupAges: a letter with no outcome is asked about when it is this old — question n at
// lookupAges[n]. The first is late enough for an event to have come by itself.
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

// lookupState is what the loop goroutine keeps between ticks. None of it is the schedule: that is
// in the rows.
type lookupState struct {
	since    time.Time // the first tick of this process; the warm-up counts from it
	queue    []lookupRow
	readAt   time.Time
	enrollAt time.Time
	pauseTo  time.Time
	off      bool
}

type lookupRow struct {
	ID         int64   `db:"id"`
	ProviderID string  `db:"provider_id"`
	To         string  `db:"to_email"`
	Delivery   *string `db:"delivery"`
	// Step is how many questions about the letter the provider has answered.
	Step int `db:"lookup_n"`
	// AgeUS is the letter's age at reading time in microseconds (now − sent_at, by the database).
	AgeUS int64 `db:"age_us"`
}

// lookupStep is how many questions a letter of this age is past: the number of lookupAges it has
// reached. A letter first asked about late (the service was down, the provider was) skips the
// questions it is too old for instead of being asked several times in a row.
func lookupStep(age time.Duration) int {
	n := 0
	for _, a := range lookupAges {
		if age >= a {
			n++
		}
	}
	return n
}

// firstLookup is lookup_at of a letter sent just now: when it is first asked about, or nil for a
// letter that never is — not an invite, sent without the provider's id, or by a sender that cannot
// be asked.
func (w *Worker) firstLookup(template, providerID string, sent time.Time) any {
	if _, ok := w.sender.(DeliveryLookup); !ok || template != KindInvite || providerID == "" {
		return nil
	}
	return sent.Add(lookupAges[0])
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
// be asked, the mailer is off, the process has just started, the provider's key cannot read
// letters, or the provider failed a moment ago. Called from the loop only.
func (w *Worker) lookupOne(ctx context.Context) (changed bool, err error) {
	lk, ok := w.sender.(DeliveryLookup)
	if !ok || !w.canSend() {
		return false, nil
	}
	now := w.clock()
	if w.lookup.since.IsZero() {
		w.lookup.since = now
	}
	if now.Sub(w.lookup.since) < lookupWarmup || now.Before(w.lookup.pauseTo) {
		return false, nil
	}
	var r lookupRow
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
		mine, err := w.claimLookup(ctx, r, now)
		if err != nil {
			return false, err
		}
		if mine {
			break
		}
	}
	age := time.Duration(r.AgeUS)*time.Microsecond + now.Sub(w.lookup.readAt)
	// The question this answer settles: every age the letter has reached, one at least.
	step := max(lookupStep(age), r.Step+1)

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
		// Throttled, down or unreachable: leave the provider alone for a while. The question is
		// not counted; the letter is due again when its lease runs out.
		w.lookup.pauseTo, w.lookup.queue = now.Add(lookupPause), nil
		return false, fmt.Errorf("platformmail: delivery lookup: %w", err)
	}
	delivery, reason, ok := classifyLastEvent(st.LastEvent)
	if !ok {
		return false, settleLookup(ctx, w.db, r, step) // nothing yet: ask again at the next age
	}
	if !recipientMatches(r.To, st.To) {
		// The answer does not name this letter's address (or names none): the letter and its
		// address are never judged by it.
		return false, w.endLookup(ctx, r.ID)
	}
	return w.recordLookup(ctx, r, step, delivery, reason, now)
}

// recordLookup writes a looked-up outcome and what follows from it in one transaction: the address
// onto the list, and the end of the letter's lookup — or, for «delayed», its next question. Only a
// letter that still has no outcome is written: an event that came while the provider was being
// asked knows more (the kind of bounce) and stays.
func (w *Worker) recordLookup(ctx context.Context, r lookupRow, step int, delivery, reason string, now time.Time) (bool, error) {
	tx, err := w.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var res sql.Result
	if delivery == DeliveryDelayed {
		// Not an end: the provider is still trying. Written once, asked about again.
		res, err = tx.ExecContext(ctx, `UPDATE platform_email SET delivery = ?, delivery_at = ? WHERE id = ? AND delivery IS NULL`,
			delivery, now, r.ID)
		if err == nil {
			err = settleLookup(ctx, tx, r, step)
		}
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE platform_email SET delivery = ?, delivery_at = ?, lookup_n = ?, lookup_at = NULL
WHERE id = ? AND (delivery IS NULL OR delivery = 'delayed')`, delivery, now, min(step, len(lookupAges)), r.ID)
	}
	if err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 1 && reason != "" {
		if err := suppress(ctx, tx, r.To, reason, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("platformmail: record looked-up delivery: %w", err)
	}
	if n == 1 && reason != "" {
		logSuppressed(ctx, reason, r.ID)
	}
	return n == 1, nil
}

// claimLookup takes a due letter for this instance: lookup_at moves a lease ahead, if the letter is
// still due, still at the question it was read at and still without an outcome. Nothing is counted
// here; an instance that dies before the answer leaves the letter due again after the lease.
func (w *Worker) claimLookup(ctx context.Context, r lookupRow, now time.Time) (bool, error) {
	res, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_at = ?
WHERE id = ? AND lookup_n = ? AND lookup_at <= ? AND status = 'sent' AND (delivery IS NULL OR delivery = 'delayed')`,
		now.Add(lookupLease), r.ID, r.Step, now)
	if err != nil {
		return false, fmt.Errorf("platformmail: take a delivery lookup: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// settleLookup counts an answered question: the letter stands at step and is asked about again
// when it is lookupAges[step] old — never, past the last age. It does nothing if the question was
// settled meanwhile (another instance asked it too after a lost lease).
func settleLookup(ctx context.Context, db sqlx.ExecerContext, r lookupRow, step int) error {
	var err error
	if step >= len(lookupAges) {
		_, err = db.ExecContext(ctx, `UPDATE platform_email SET lookup_n = ?, lookup_at = NULL WHERE id = ? AND lookup_n = ?`,
			len(lookupAges), r.ID, r.Step)
	} else {
		_, err = db.ExecContext(ctx, `UPDATE platform_email SET lookup_n = ?, lookup_at = TIMESTAMPADD(MICROSECOND, ?, sent_at)
WHERE id = ? AND lookup_n = ?`, step, lookupAges[step].Microseconds(), r.ID, r.Step)
	}
	if err != nil {
		return fmt.Errorf("platformmail: settle a delivery lookup: %w", err)
	}
	return nil
}

// endLookup: this letter is not asked about again.
func (w *Worker) endLookup(ctx context.Context, id int64) error {
	if _, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_n = ?, lookup_at = NULL WHERE id = ?`, len(lookupAges), id); err != nil {
		return fmt.Errorf("platformmail: end a delivery lookup: %w", err)
	}
	return nil
}

// readLookups queues the letters that are due, the longest due first, after tidying the schedule:
// a due letter whose lookup is over (it has an outcome, or left the window) loses its lookup_at,
// and once an hour the letters sent without one get it.
//
// The due letters are read by idx_platform_email_lookup_at alone: the index holds the letters
// still to be asked about, a handful, and they come out of it in order.
func (w *Worker) readLookups(ctx context.Context, now time.Time) error {
	w.lookup.readAt = now
	oldest := now.Add(-lookupWindow)
	if _, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_at = NULL
WHERE lookup_at <= ? AND (status <> 'sent' OR sent_at IS NULL OR sent_at <= ? OR (delivery IS NOT NULL AND delivery <> 'delayed'))`,
		now, oldest); err != nil {
		return fmt.Errorf("platformmail: close delivery lookups: %w", err)
	}
	if w.lookup.off {
		return nil
	}
	if w.lookup.enrollAt.IsZero() || now.Sub(w.lookup.enrollAt) >= lookupEnrollEvery {
		if err := w.enrollLookups(ctx, now); err != nil {
			return err
		}
		w.lookup.enrollAt = now
	}
	if err := w.db.SelectContext(ctx, &w.lookup.queue, `SELECT id, provider_id, to_email, delivery, lookup_n,
  TIMESTAMPDIFF(MICROSECOND, sent_at, ?) AS age_us
FROM platform_email
WHERE lookup_at <= ? AND status = 'sent' AND provider_id IS NOT NULL AND provider_id <> ''
  AND (delivery IS NULL OR delivery = 'delayed') AND sent_at > ?
ORDER BY lookup_at, id LIMIT ?`, now, now, oldest, lookupBatch); err != nil {
		return fmt.Errorf("platformmail: read delivery lookups: %w", err)
	}
	return nil
}

// enrollLookups gives a lookup_at to the invite letters that were sent without one and are still
// inside the window with no outcome: the letters of a build older than the lookup (it sends
// without lookup_at), during a rollout or after a rollback. A letter this build sent has one from
// the start; a letter whose lookup ended has lookup_n past 0 or an outcome, and is not taken.
//
// created_at bounds the read through idx_platform_email_template_created: a letter is sent before
// its kind's expiry or not at all, so a letter sent inside the window was queued no earlier than
// the window plus that expiry ago.
func (w *Worker) enrollLookups(ctx context.Context, now time.Time) error {
	if _, err := w.db.ExecContext(ctx, `UPDATE platform_email SET lookup_at = TIMESTAMPADD(MICROSECOND, ?, sent_at)
WHERE template = 'invite' AND created_at > ? AND status = 'sent' AND lookup_at IS NULL AND lookup_n = 0
  AND provider_id IS NOT NULL AND provider_id <> '' AND (delivery IS NULL OR delivery = 'delayed') AND sent_at > ?`,
		lookupAges[0].Microseconds(), now.Add(-lookupWindow-letterTable[KindInvite].expiry), now.Add(-lookupWindow)); err != nil {
		return fmt.Errorf("platformmail: enroll delivery lookups: %w", err)
	}
	return nil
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
