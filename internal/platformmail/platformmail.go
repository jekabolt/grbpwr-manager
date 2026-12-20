// Package platformmail sends the platform's own letters (verify, reset, invite, restore, ...) from the
// control-plane outbox platform_email through Resend, and blanks codes and links in the outbox once
// their letter has expired (02-DESIGN §5).
//
// A row is written by the identity code inside the transaction that creates its token; this worker
// only reads it. With PLATFORM_MAILER_ENABLED=false a row is marked skipped and its payload stays
// (tests and the golden case read the code from it while it is valid). With the mailer on but its
// key or from-address missing, rows stay pending until the settings are fixed.
//
// A send never runs inside a transaction: the row is leased (lease_until) and its attempt counted in
// a short commit, Resend is called, then the outcome is written only if the lease is still ours. A
// crash mid-send leaves the lease to expire and the row is sent again under the same idempotency
// key. The retry time lives in the row (next_attempt_at), so restarts and replicas share it.
package platformmail

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io"
	"log/slog"
	"net/http"
	netmail "net/mail"
	"sort"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/mail"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/openapi/gen/resend"
	"github.com/jmoiron/sqlx"
)

//go:embed templates/*.gohtml
var templateFS embed.FS

const (
	defaultInterval = 5 * time.Second
	batchSize       = 20
	maxAttempts     = 5
	retryBase       = 30 * time.Second
	retryMax        = 10 * time.Minute
	sweepEvery      = time.Hour
	sendTimeout     = 20 * time.Second
	leaseFor        = time.Minute // > sendTimeout: a live send never loses its lease
	resendBaseURL   = "https://api.resend.com/"
	maxErrorLen     = 500
)

// Message is one rendered letter.
type Message struct {
	From, To, Subject, HTML, Text string
}

// Sender delivers a message. idempotencyKey makes a retried send of the same row a no-op upstream.
type Sender interface {
	Send(ctx context.Context, m Message, idempotencyKey string) error
}

// IDSender is a Sender that also returns the provider's id of the accepted letter; the worker keeps
// it (platform_email.provider_id) so a delivery event can be matched to its letter.
type IDSender interface {
	SendID(ctx context.Context, m Message, idempotencyKey string) (providerID string, err error)
}

// PermanentError is a send failure retrying cannot fix (a 4xx other than 408/429).
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// Config is the worker's view of the platform settings.
type Config struct {
	Enabled    bool   // PLATFORM_MAILER_ENABLED
	From       string // PLATFORM_MAIL_FROM, e.g. "lekalo <no-reply@lekalo.studio>"
	BaseDomain string // PLATFORM_BASE_DOMAIN: the letters' footer and address line
	// SuppressBounceFor / SuppressComplaintFor: how long an address stays on the suppression list
	// after its last permanent bounce / spam complaint (X6). Zero = the defaults (30 / 180 days).
	SuppressBounceFor, SuppressComplaintFor time.Duration
}

// Default suppression windows (X6): a mailbox that bounced may be fixed; a complaint is a person's
// own wish and lasts longer. Both run from the last event, so a repeat extends them.
const (
	DefaultSuppressBounceFor    = 30 * 24 * time.Hour
	DefaultSuppressComplaintFor = 180 * 24 * time.Hour
)

// ErrNotConfigured: the mailer is on but has no sender or from-address; rows stay pending.
var ErrNotConfigured = errors.New("platformmail: PLATFORM_MAILER_ENABLED is on but PLATFORM_MAIL_FROM or the Resend key is missing; letters wait")

// Worker drains platform_email.
type Worker struct {
	db       *sqlx.DB
	sender   Sender // nil with the mailer on: rows wait (ErrNotConfigured)
	cfg      Config
	tpl      *templates
	known    string // kindsSQL(letterKinds): the kinds claim takes
	now      func() time.Time
	interval time.Duration
	lookup   lookupState // the delivery lookup's memory (lookup.go); the loop goroutine's own
}

// New builds a worker. sender may be nil when no Resend key is configured.
func New(db *sqlx.DB, sender Sender, cfg Config) (*Worker, error) {
	if db == nil {
		return nil, errors.New("platformmail: db is required")
	}
	tpl, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	cfg.BaseDomain = strings.ToLower(strings.Trim(strings.TrimSpace(cfg.BaseDomain), "./"))
	cfg.From = senderFrom(cfg.From)
	return &Worker{db: db, sender: sender, cfg: cfg, tpl: tpl, known: kindsSQL(letterKinds), now: time.Now, interval: defaultInterval}, nil
}

// SenderName is the name the inbox shows for a PLATFORM_MAIL_FROM that carries only an address.
const SenderName = "lekalo"

// senderFrom is the letters' From: PLATFORM_MAIL_FROM as set when it names a sender, else the bare
// address under SenderName ("no-reply@lekalo.studio" → "lekalo <no-reply@lekalo.studio>"), so the
// inbox shows "lekalo" and never "no-reply". A value that does not parse is left as it is.
func senderFrom(from string) string {
	from = strings.TrimSpace(from)
	a, err := netmail.ParseAddress(from)
	if err != nil || a.Name != "" {
		return from
	}
	return SenderName + " <" + a.Address + ">"
}

// SetClock replaces the clock (tests).
func (w *Worker) SetClock(now func() time.Time) { w.now = now }

func (w *Worker) clock() time.Time { return w.now().UTC().Truncate(time.Millisecond) }

// Start runs the loop until stop is called; stop waits for the loop to finish its current row.
func (w *Worker) Start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.loop(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func (w *Worker) loop(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	lastSweep := time.Time{}
	for {
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Default().ErrorContext(ctx, "platformmail: tick", slog.String("err", err.Error()))
		}
		if _, err := w.lookupOne(ctx); err != nil && ctx.Err() == nil {
			slog.Default().WarnContext(ctx, "platformmail: delivery lookup", slog.String("err", err.Error()))
		}
		if now := w.clock(); now.Sub(lastSweep) >= sweepEvery {
			if n, err := w.Sweep(ctx); err != nil {
				if ctx.Err() == nil {
					slog.Default().ErrorContext(ctx, "platformmail: sweep", slog.String("err", err.Error()))
				}
			} else {
				lastSweep = now
				if n > 0 {
					slog.Default().InfoContext(ctx, "platformmail: blanked expired codes and links", slog.Int64("rows", n))
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (w *Worker) canSend() bool { return w.cfg.Enabled && w.sender != nil && w.cfg.From != "" }

type outboxRow struct {
	ID       int64  `db:"id"`
	To       string `db:"to_email"`
	Template string `db:"template"`
	Payload  []byte `db:"payload"`
	Attempts int    `db:"attempts"`
	// AgeUS is the row's age at claim time in microseconds (now − created_at, by the database).
	AgeUS int64 `db:"age_us"`
	// Suppressed is the suppression reason of the recipient ("" = none), read only for the letters
	// that honour the list (SuppressionApplies).
	Suppressed string `db:"suppressed"`
	// TeamLetter: the row names a team (invite, join_code, join_request, join_approved); TeamStatus
	// is that team's status now ("" = the team row is gone).
	TeamLetter bool   `db:"team_letter"`
	TeamStatus string `db:"team_status"`
}

// TeamUnavailableError is last_error of a team letter whose team is no longer active (deleted,
// suspended, wiped) when the worker picks it up: it is never sent.
const TeamUnavailableError = "team unavailable"

// Payload is a platform_email payload (written by platformstore).
type Payload struct {
	Link     string `json:"link"`
	Code     string `json:"code"`
	TeamName string `json:"team_name"`
	Slug     string `json:"slug"`
	From     string `json:"from"`
	Email    string `json:"email"` // team_request: who asked for the team; operator_alert: whose app
	Event    string `json:"event"` // operator_alert: setup | reset | recovery
	// Until is the end of a deleted account's restore window (restore, account_deleted); Deleted is
	// when it was deleted (only the restore letter a sign-up with the account's email asked for).
	Until   *time.Time `json:"until"`
	Deleted *time.Time `json:"deleted"`
	// Groups are the task letters' blocks (task_digest, task_due): overdue / today / tomorrow / inbox.
	Groups []TaskGroup `json:"groups,omitempty"`
}

// TaskGroup is one block of a task letter: a name, a count line and its rows, ready to print.
type TaskGroup struct {
	Name  string     `json:"name"`
	Count string     `json:"count"`
	Red   bool       `json:"red,omitempty"`
	Rows  []TaskLine `json:"rows"`
}

// TaskLine is one row of a task letter: the task's ticker, its title and a short right-hand note.
type TaskLine struct {
	Ticker string `json:"ticker"`
	Title  string `json:"title"`
	Note   string `json:"note,omitempty"`
}

// Tick handles up to one batch of due pending rows (FOR UPDATE SKIP LOCKED plus the lease: two
// instances never send the same row at once). It returns how many rows changed status. With the
// mailer on but unconfigured it touches nothing and answers ErrNotConfigured (the loop logs it).
func (w *Worker) Tick(ctx context.Context) (int, error) {
	if w.cfg.Enabled && !w.canSend() {
		return 0, ErrNotConfigured
	}
	var lastID int64
	done := 0
	for range batchSize {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		id, changed, err := w.one(ctx, lastID)
		if err != nil {
			return done, err
		}
		if id == 0 {
			return done, nil
		}
		lastID = id
		if changed {
			done++
		}
	}
	return done, nil
}

// one claims the next due pending row after afterID and acts on it. id 0 = nothing left.
func (w *Worker) one(ctx context.Context, afterID int64) (id int64, changed bool, err error) {
	now := w.clock()
	r, m, lease, changed, err := w.claim(ctx, afterID, now)
	if err != nil || r.ID == 0 || changed {
		return r.ID, changed, err
	}
	// The row is leased and committed: no transaction or row lock is held during the call.
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	var providerID string
	var serr error
	key := fmt.Sprintf("platform-email-%d", r.ID)
	if ids, ok := w.sender.(IDSender); ok {
		providerID, serr = ids.SendID(sctx, m, key)
	} else {
		serr = w.sender.Send(sctx, m, key)
	}
	cancel()
	attempts := r.Attempts + 1
	done := w.clock()
	var perm *PermanentError
	switch {
	case serr == nil:
		return r.ID, true, w.finish(ctx, r.ID, lease, `status = 'sent', sent_at = ?, last_error = NULL, provider_id = ?, lookup_at = ?`, done,
			nullable(providerID), w.firstLookup(r.Template, providerID, done))
	case errors.As(serr, &perm) || attempts >= maxAttempts:
		slog.Default().ErrorContext(ctx, "platformmail: letter failed", slog.Int64("id", r.ID), slog.String("template", r.Template),
			slog.String("err", truncate(serr.Error())))
		return r.ID, true, w.finish(ctx, r.ID, lease, `status = 'failed', last_error = ?`, truncate(serr.Error()))
	default:
		next := done.Add(mail.RetryDelayAfterAttempt(retryBase, retryMax, attempts))
		return r.ID, false, w.finish(ctx, r.ID, lease, `next_attempt_at = ?, last_error = ?`, next, truncate(serr.Error()))
	}
}

// claim locks the next due row in a short transaction. A disabled mailer marks it skipped; a
// payload that cannot be sent marks it failed (changed=true). Otherwise it counts the attempt,
// leases the row until lease and commits, returning the rendered message.
func (w *Worker) suppressBounceFor() time.Duration {
	if w.cfg.SuppressBounceFor > 0 {
		return w.cfg.SuppressBounceFor
	}
	return DefaultSuppressBounceFor
}

func (w *Worker) suppressComplaintFor() time.Duration {
	if w.cfg.SuppressComplaintFor > 0 {
		return w.cfg.SuppressComplaintFor
	}
	return DefaultSuppressComplaintFor
}

func (w *Worker) claim(ctx context.Context, afterID int64, now time.Time) (r outboxRow, m Message, lease time.Time, changed bool, err error) {
	tx, err := w.db.BeginTxx(ctx, nil)
	if err != nil {
		return r, m, lease, false, fmt.Errorf("platformmail: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.GetContext(ctx, &r, `SELECT e.id, e.to_email, e.template, e.payload, e.attempts,
  TIMESTAMPDIFF(MICROSECOND, e.created_at, ?) AS age_us,
  COALESCE((SELECT s.reason FROM platform_mail_suppression s WHERE s.email = e.to_email
    AND s.last_at >= IF(s.reason = 'complaint', ?, ?)), '') AS suppressed,
  e.team_id IS NOT NULL AS team_letter,
  COALESCE((SELECT t.status FROM team t WHERE t.id = e.team_id), '') AS team_status
FROM platform_email e
WHERE e.status = 'pending' AND e.template IN (`+w.known+`) AND e.id > ? AND (e.next_attempt_at IS NULL OR e.next_attempt_at <= ?) AND (e.lease_until IS NULL OR e.lease_until <= ?)
ORDER BY e.id LIMIT 1 FOR UPDATE OF e SKIP LOCKED`, now, now.Add(-w.suppressComplaintFor()), now.Add(-w.suppressBounceFor()), afterID, now, now); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return outboxRow{}, m, lease, false, nil
		}
		return outboxRow{}, m, lease, false, fmt.Errorf("platformmail: claim: %w", err)
	}
	set := func(q string, args ...any) error {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return fmt.Errorf("platformmail: update row: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("platformmail: commit: %w", err)
		}
		return nil
	}
	if !w.cfg.Enabled {
		return r, m, lease, true, set(`UPDATE platform_email SET status = 'skipped' WHERE id = ?`, r.ID)
	}
	// A queued team letter (an invite above all) goes only while its team is active: a team deleted
	// or suspended after the letter was queued never mails a way in.
	if r.TeamLetter && r.TeamStatus != "active" {
		return r, m, lease, true, set(`UPDATE platform_email SET status = 'failed', last_error = ?, lease_until = NULL WHERE id = ?`,
			TeamUnavailableError, r.ID)
	}
	if r.Suppressed != "" && SuppressionApplies(r.Template) {
		return r, m, lease, true, set(`UPDATE platform_email SET status = 'failed', last_error = ?, lease_until = NULL WHERE id = ?`,
			SuppressedError+r.Suppressed, r.ID)
	}
	var p Payload
	// The way in is checked by its age here, before render and lease: Sweep blanks it only later.
	if err := json.Unmarshal(r.Payload, &p); err != nil || !sendable(r.Template, p) ||
		expired(r.Template, time.Duration(r.AgeUS)*time.Microsecond) {
		return r, m, lease, true, set(`UPDATE platform_email SET status = 'failed', last_error = ?, lease_until = NULL WHERE id = ?`,
			"expired before send", r.ID)
	}
	m, err = w.tpl.render(r.Template, p, w.cfg.BaseDomain)
	if err != nil {
		return r, m, lease, true, set(`UPDATE platform_email SET status = 'failed', last_error = ?, lease_until = NULL WHERE id = ?`,
			truncate(err.Error()), r.ID)
	}
	m.From, m.To = w.cfg.From, r.To
	lease = now.Add(leaseFor)
	return r, m, lease, false, set(`UPDATE platform_email SET attempts = attempts + 1, lease_until = ? WHERE id = ?`, lease, r.ID)
}

// finish writes a send's outcome and drops the lease, only while the lease is still ours.
func (w *Worker) finish(ctx context.Context, id int64, lease time.Time, assign string, args ...any) error {
	args = append(args, id, lease)
	r, err := w.db.ExecContext(ctx, `UPDATE platform_email SET `+assign+`, lease_until = NULL
WHERE id = ? AND status = 'pending' AND lease_until = ?`, args...)
	if err != nil {
		return fmt.Errorf("platformmail: finish row: %w", err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		slog.Default().WarnContext(ctx, "platformmail: lease lost before the outcome was written", slog.Int64("id", id))
	}
	return nil
}

// Sweep blanks code and link in payloads whose way in has expired (letterTable's expiry per kind):
// no live secret sits in plain text past its expiry.
func (w *Worker) Sweep(ctx context.Context) (int64, error) {
	cond, args := sweepSQL(w.clock())
	r, err := w.db.ExecContext(ctx, `UPDATE platform_email SET payload = JSON_REMOVE(payload, '$.code', '$.link')
WHERE JSON_CONTAINS_PATH(payload, 'one', '$.code', '$.link') AND (`+cond+`)`, args...)
	if err != nil {
		return 0, fmt.Errorf("platformmail: sweep: %w", err)
	}
	return r.RowsAffected()
}

// nullable is s, or SQL NULL when s is empty.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func truncate(s string) string {
	if len(s) > maxErrorLen {
		return s[:maxErrorLen]
	}
	return s
}

// --- templates ---

type templates struct {
	html map[string]*htmltemplate.Template
	text map[string]*texttemplate.Template
}

// Kinds of letter (platform_email.template).
const (
	KindVerify = "verify"
	KindReset  = "reset"
	KindInvite = "invite"
	// KindJoinCode confirms the email of a sign-up that intends to join an existing team.
	KindJoinCode = "join_code"
	// KindJoinRequest notifies a team's owners that its join-link queue has a new request.
	KindJoinRequest = "join_request"
	// KindJoinApproved tells the requester that the team approved the join.
	KindJoinApproved = "join_approved"
	// KindTeamRequest goes to each operator when a confirmed sign-up waits for approval.
	KindTeamRequest = "team_request"
	// KindTeamApproved goes to the team's owner when an operator approves it.
	KindTeamApproved = "team_approved"
	// KindRestore carries the code and link that bring a deleted account back.
	KindRestore = "restore"
	// KindAccountDeleted confirms an account delete and says until when it can be restored.
	KindAccountDeleted = "account_deleted"
	// KindOperatorSetup carries the code an operator types before a first authenticator-app setup.
	KindOperatorSetup = "operator_setup"
	// KindOperatorAlert tells every operator an app was set up, reset, or a recovery code was used.
	KindOperatorAlert = "operator_alert"
	// KindTaskDigest is a member's morning list: overdue, due today and tomorrow, unread inbox lines.
	KindTaskDigest = "task_digest"
	// KindTaskDue reminds the assignees of one task that it is due tomorrow.
	KindTaskDue = "task_due"
	// KindPasswordSet tells a member that an owner of a team set their password, and who.
	KindPasswordSet = "password_set"
	// KindPasswordChanged tells an account its password was changed from the profile, with a
	// forgot-password link for the case it was not its owner.
	KindPasswordChanged = "password_changed"
	// KindEmailAdd carries the code that confirms an address an account without email adds.
	KindEmailAdd = "email_add"
)

// need is what a queued letter must still carry to go out.
type need int

const (
	needNothing need = iota // a notice: no link, no code (operator_alert)
	needLink                // the link it prints as its button (and the code beside it, if any)
	needCode                // the code it prints, no link (operator_setup, email_add, join_code)
)

// letterKind is one kind of letter: what it needs to be sent and how long its way in lives. expiry 0
// = nothing secret in it (a plain link to a page, or none): Sweep never blanks it. A letter whose
// need was swept (or never queued) is marked failed, «expired before send».
type letterKind struct {
	needs  need
	expiry time.Duration
}

// letterTable has a row for every kind in the platform_email.template ENUM and a template for each
// (TestLetterTableMatchesTemplateEnum turns a kind without a row red). claim takes only these kinds
// from the queue: a letter of a kind an older worker does not know (a rollout runs both for minutes)
// stays pending for the new one instead of being marked failed.
var letterTable = map[string]letterKind{
	KindVerify:          {needLink, 24 * time.Hour},
	KindJoinCode:        {needCode, 24 * time.Hour},
	KindReset:           {needLink, time.Hour},
	KindRestore:         {needLink, time.Hour},
	KindInvite:          {needLink, 7 * 24 * time.Hour},
	KindEmailAdd:        {needCode, time.Hour},
	KindOperatorSetup:   {needCode, 10 * time.Minute}, // the second-step ticket's life (platformauth.SecondStepPolicy)
	KindOperatorAlert:   {needNothing, 0},
	KindJoinRequest:     {needLink, 0},
	KindJoinApproved:    {needLink, 0},
	KindTeamRequest:     {needLink, 0},
	KindTeamApproved:    {needLink, 0},
	KindAccountDeleted:  {needLink, 0}, // the root site's /restore page, no token
	KindTaskDigest:      {needLink, 0},
	KindTaskDue:         {needLink, 0},
	KindPasswordSet:     {needLink, 0},
	KindPasswordChanged: {needLink, 0},
}

// letterKinds are letterTable's kinds, sorted (templates are parsed and claimed in this order).
var letterKinds = func() []string {
	ks := make([]string, 0, len(letterTable))
	for k := range letterTable {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}()

// kindsSQL is a quoted SQL list of kinds for claim (constants: no user input).
func kindsSQL(kinds []string) string { return "'" + strings.Join(kinds, "', '") + "'" }

// sendable reports whether a payload still carries what its kind needs (letterTable).
func sendable(kind string, p Payload) bool {
	k, ok := letterTable[kind]
	if !ok {
		return false
	}
	switch k.needs {
	case needLink:
		return p.Link != ""
	case needCode:
		return p.Code != ""
	default:
		return true
	}
}

// expired reports whether a letter of this age carries a dead way in (letterTable's expiry; 0 =
// nothing to expire). The token behind it dies at the same age, so the letter would open nothing.
func expired(kind string, age time.Duration) bool {
	e := letterTable[kind].expiry
	return e > 0 && age >= e
}

// sweepSQL is Sweep's condition and its cut-offs: per expiry, the kinds whose way in lives that
// long, older than now minus it. Built from letterTable (constants: no user input).
func sweepSQL(now time.Time) (string, []any) {
	byExpiry := map[time.Duration][]string{}
	for _, k := range letterKinds {
		if e := letterTable[k].expiry; e > 0 {
			byExpiry[e] = append(byExpiry[e], k)
		}
	}
	expiries := make([]time.Duration, 0, len(byExpiry))
	for e := range byExpiry {
		expiries = append(expiries, e)
	}
	sort.Slice(expiries, func(i, j int) bool { return expiries[i] < expiries[j] })
	parts := make([]string, 0, len(expiries))
	args := make([]any, 0, len(expiries))
	for _, e := range expiries {
		parts = append(parts, "(template IN ("+kindsSQL(byExpiry[e])+") AND created_at < ?)")
		args = append(args, now.Add(-e))
	}
	return strings.Join(parts, " OR "), args
}

type buttonData struct{ Link, Label string }

type letterData struct {
	Subject, Address, Code, Link, Team, From, Base, Email string
	// Until and Deleted are dates as the letters show them ("dec 19"); "" = none.
	Until, Deleted string
	// Event is the operator_alert line ("app set up", "app reset", "recovery code used").
	Event string
	// Groups are the task letters' blocks.
	Groups []TaskGroup
	// Ignore adds the «not expecting this? ignore it» line above the footer (ignoreLine).
	Ignore bool
}

// ignoreLine: the letters someone may ask for with another person's address (sign-up and join
// codes, invites, resets, restores, an added address's code) end with «not expecting this? ignore it».
// «password changed» does not: a change its owner did not make is not to be ignored (its line is
// «not you?» and the forgot-password button).
var ignoreLine = map[string]bool{KindVerify: true, KindJoinCode: true, KindInvite: true, KindReset: true, KindRestore: true, KindEmailAdd: true}

// day renders a date as the letters show it: "dec 19" (UTC).
func day(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return strings.ToLower(t.UTC().Format("Jan 2"))
}

func parseTemplates() (*templates, error) {
	t := &templates{html: map[string]*htmltemplate.Template{}, text: map[string]*texttemplate.Template{}}
	funcs := htmltemplate.FuncMap{"button": func(link, label string) buttonData { return buttonData{link, label} }}
	for _, k := range letterKinds {
		h, err := htmltemplate.New("layout").Funcs(funcs).ParseFS(templateFS, "templates/layout.html.gohtml", "templates/"+k+".html.gohtml")
		if err != nil {
			return nil, fmt.Errorf("platformmail: parse %s html: %w", k, err)
		}
		x, err := texttemplate.New(k+".txt.gohtml").ParseFS(templateFS, "templates/"+k+".txt.gohtml")
		if err != nil {
			return nil, fmt.Errorf("platformmail: parse %s text: %w", k, err)
		}
		t.html[k], t.text[k] = h, x
	}
	return t, nil
}

// operatorEvents are the operator_alert lines by event.
var operatorEvents = map[string]string{"setup": "app set up", "reset": "app reset", "recovery": "recovery code used"}

// spaced renders a six-digit code as the letter shows it: "482 913".
func spaced(code string) string {
	if len(code) != 6 {
		return code
	}
	return code[:3] + " " + code[3:]
}

func (t *templates) render(kind string, p Payload, base string) (Message, error) {
	h, ok := t.html[kind]
	if !ok {
		return Message{}, fmt.Errorf("platformmail: unknown template %q", kind)
	}
	d := letterData{Code: spaced(p.Code), Link: p.Link, Team: p.TeamName, From: p.From, Base: base, Email: p.Email,
		Until: day(p.Until), Deleted: day(p.Deleted)}
	if p.Slug != "" && base != "" {
		d.Address = strings.TrimSuffix(strings.TrimPrefix(platformurl.Workspace(base, p.Slug, "/", nil, ""), "https://"), "/")
	}
	switch kind {
	case KindVerify:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: verify letter without a code")
		}
		d.Subject = d.Code + " · confirm email"
	case KindReset:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: reset letter without a code")
		}
		d.Subject = d.Code + " · reset password"
	case KindInvite:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: invite letter without a team")
		}
		d.Subject = "join " + p.TeamName
	case KindJoinCode:
		if p.Code == "" || p.TeamName == "" {
			return Message{}, errors.New("platformmail: join code letter without a code or team")
		}
		d.Subject = d.Code + " · join " + p.TeamName
	case KindJoinRequest:
		if p.TeamName == "" || p.Slug == "" || p.Email == "" {
			return Message{}, errors.New("platformmail: join request letter without a team or email")
		}
		d.Subject = "join request · " + p.TeamName
	case KindJoinApproved:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: join approved letter without a team")
		}
		d.Subject = p.TeamName + " · joined"
	case KindTeamRequest:
		if p.TeamName == "" || p.Slug == "" {
			return Message{}, errors.New("platformmail: team request letter without a team")
		}
		d.Subject = "new team · " + p.TeamName
	case KindTeamApproved:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: team approved letter without a team")
		}
		d.Subject = p.TeamName + " · approved"
	case KindRestore:
		if p.Code == "" || d.Until == "" {
			return Message{}, errors.New("platformmail: restore letter without a code or a date")
		}
		d.Subject = d.Code + " · restore account"
	case KindPasswordSet:
		if p.TeamName == "" || p.From == "" {
			return Message{}, errors.New("platformmail: password set letter without a team or a name")
		}
		d.Subject = p.TeamName + " · password changed"
	case KindPasswordChanged:
		if p.Link == "" {
			return Message{}, errors.New("platformmail: password changed letter without a link")
		}
		d.Subject = "password changed"
	case KindEmailAdd:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: email add letter without a code")
		}
		d.Subject = d.Code + " · confirm email"
	case KindAccountDeleted:
		if d.Until == "" {
			return Message{}, errors.New("platformmail: account deleted letter without a date")
		}
		d.Subject = "account deleted"
	case KindOperatorSetup:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: operator setup letter without a code")
		}
		d.Subject = d.Code + " · console setup"
	case KindOperatorAlert:
		d.Event = operatorEvents[p.Event]
		if d.Event == "" || p.Email == "" {
			return Message{}, errors.New("platformmail: operator alert letter without an event or an email")
		}
		d.Subject = "console · " + d.Event
	case KindTaskDigest, KindTaskDue:
		if len(p.Groups) == 0 || p.Event == "" {
			return Message{}, errors.New("platformmail: task letter without tasks or a subject")
		}
		d.Groups, d.Event = p.Groups, p.Event
		if kind == KindTaskDigest {
			d.Subject = p.TeamName + " · " + p.Event
		} else {
			d.Subject = "due tomorrow · " + p.Event
		}
	}
	d.Ignore = ignoreLine[kind]
	var hb, tb bytes.Buffer
	if err := h.ExecuteTemplate(&hb, "layout", d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s html: %w", kind, err)
	}
	if err := t.text[kind].Execute(&tb, d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s text: %w", kind, err)
	}
	return Message{Subject: d.Subject, HTML: hb.String(), Text: tb.String()}, nil
}

// --- Resend ---

type resendSender struct{ cli *resend.Client }

// NewResendSender builds a Sender on the generated Resend client with this API key.
func NewResendSender(apiKey string) (Sender, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("platformmail: no Resend API key")
	}
	cli, err := resend.NewClient(resendBaseURL,
		resend.WithHTTPClient(&http.Client{Timeout: sendTimeout}),
		resend.ClientOption(func(rc *resend.Client) error {
			rc.RequestEditors = append(rc.RequestEditors, func(_ context.Context, r *http.Request) error {
				r.Header.Set("Authorization", "Bearer "+apiKey)
				return nil
			})
			return nil
		}))
	if err != nil {
		return nil, fmt.Errorf("platformmail: resend client: %w", err)
	}
	return &resendSender{cli: cli}, nil
}

func (s *resendSender) Send(ctx context.Context, m Message, key string) error {
	_, err := s.SendID(ctx, m, key)
	return err
}

// SendID sends m and returns Resend's id of the accepted letter ("" when its answer carried none:
// the letter is sent all the same, only its delivery events cannot be matched).
func (s *resendSender) SendID(ctx context.Context, m Message, key string) (string, error) {
	html, text := m.HTML, m.Text
	resp, err := s.cli.PostEmails(ctx, resend.SendEmailRequest{From: m.From, To: []string{m.To}, Subject: m.Subject,
		Html: &html, Text: &text}, func(_ context.Context, r *http.Request) error {
		r.Header.Set("Idempotency-Key", key)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("platformmail: send: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var ok struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &ok) != nil || len(ok.ID) > 64 {
			ok.ID = ""
		}
		return ok.ID, nil
	}
	herr := &mail.HTTPSendError{StatusCode: resp.StatusCode, Body: string(body)}
	if resp.StatusCode == http.StatusTooManyRequests || mail.IsTransientSendFailure(herr) {
		return "", herr
	}
	return "", &PermanentError{Err: herr}
}
