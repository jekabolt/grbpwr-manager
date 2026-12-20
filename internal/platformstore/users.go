package platformstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
)

// Identity errors (B3). Callers map every one of them to a generic answer; they never reach a client
// as text.
var (
	// ErrTokenInvalid: the link or code is unknown, wrong, used, expired, dead or locked.
	ErrTokenInvalid = errors.New("platformstore: invalid or expired token")
	// ErrSlugTaken: the workspace address is held by another team.
	ErrSlugTaken = errors.New("platformstore: address taken")
	// ErrHandleTaken: the chosen handle belongs to another user.
	ErrHandleTaken = errors.New("platformstore: handle taken")
	// ErrWrongPassword: an existing account's password did not match.
	ErrWrongPassword = errors.New("platformstore: wrong password")
	// ErrTeamNotReady: the team is still being provisioned.
	ErrTeamNotReady = errors.New("platformstore: team not ready")
	// ErrTeamReadOnly: the team is suspended.
	ErrTeamReadOnly = errors.New("platformstore: team read-only")
	// ErrTeamAwaitingApproval: the team is confirmed and waits for an operator's approval.
	ErrTeamAwaitingApproval = errors.New("platformstore: team awaiting approval")
	// ErrTermsRequired: an invite would create an account and the terms were not accepted.
	ErrTermsRequired = errors.New("platformstore: terms not accepted")
	// ErrAlreadyMember: the invite is for a person who is already an active member of the team.
	ErrAlreadyMember = errors.New("platformstore: already a member")
)

// User statuses (platform_user.status).
const (
	UserPending  = "pending"
	UserActive   = "active"
	UserDisabled = "disabled"
	// UserDeleted: the person deleted the account (S4b); it can be restored until purge_at.
	UserDeleted = "deleted"
)

// maxHandleTries bounds the -2, -3 … search for a derived handle; after it, randomHandleTries
// candidates with a random tail (base-xxxxxx) follow, so a derived handle is always found (a 51st
// info@… is not refused).
const (
	maxHandleTries    = 50
	randomHandleTries = 8
	// handleMaxLen is a handle's length rule (platformauth: 2–63 of [a-z0-9._-]); the column is 64.
	handleMaxLen = 63
	// handleTailLen is the random tail's length; with its dash, a random candidate is the base cut
	// to handleMaxLen-1-handleTailLen plus "-" and the tail.
	handleTailLen = 6
)

const handleTailChars = "abcdefghijklmnopqrstuvwxyz0123456789"

// randomHandleCandidate is base-<6 of a–z0–9 from crypto/rand>, the base cut so the whole fits.
func randomHandleCandidate(base string) (string, error) {
	if limit := handleMaxLen - 1 - handleTailLen; len(base) > limit {
		base = base[:limit]
	}
	tail := make([]byte, handleTailLen)
	if _, err := rand.Read(tail); err != nil {
		return "", fmt.Errorf("platformstore: random handle: %w", err)
	}
	for i, b := range tail {
		tail[i] = handleTailChars[int(b)%len(handleTailChars)]
	}
	return base + "-" + string(tail), nil
}

// takenHandlesTx is every handle and public username that is base or base-…, in one read: the
// numbered candidates known taken are skipped without an insert (50 failed inserts cost 1.5 s). It
// is only a hint: each candidate is still inserted against the unique key and checked against the
// public usernames under lock, so a name taken a moment later is still caught.
func takenHandlesTx(ctx context.Context, tx *sqlx.Tx, base string) (map[string]bool, error) {
	like := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(base) + "-%"
	var names []string
	if err := tx.SelectContext(ctx, &names, `SELECT handle FROM platform_user WHERE handle = ? OR handle LIKE ?
UNION SELECT public_username FROM platform_user WHERE public_username = ? OR public_username LIKE ?`,
		base, like, base, like); err != nil {
		return nil, fmt.Errorf("platformstore: read taken handles: %w", err)
	}
	taken := make(map[string]bool, len(names))
	for _, n := range names {
		taken[strings.ToLower(n)] = true
	}
	return taken, nil
}

// User is one platform_user row.
type User struct {
	ID              int64          `db:"id"`
	Email           sql.NullString `db:"email"`
	Handle          string         `db:"handle"`
	PublicUsername  sql.NullString `db:"public_username"`
	PasswordHash    string         `db:"password_hash"`
	EmailVerifiedAt sql.NullTime   `db:"email_verified_at"`
	IsOperator      bool           `db:"is_operator"`
	Status          string         `db:"status"`
	CodeFailures    int            `db:"code_failures"`
	FailuresSince   sql.NullTime   `db:"code_failures_since"`
	LockedUntil     sql.NullTime   `db:"code_locked_until"`
	// CredGen is credential_gen: a session opened for this read is created only while it is unchanged.
	CredGen int64 `db:"credential_gen"`
	// DeletedAt and PurgeAt are set while the account is deleted: when it was deleted and the last
	// moment it can be restored.
	DeletedAt sql.NullTime `db:"deleted_at"`
	PurgeAt   sql.NullTime `db:"purge_at"`
	// PasswordSetTeam is the team whose owner set this password (SetMemberPassword), until a reset
	// by letter or code clears it (or, with no email, the account's own change): see teamSetElsewhere.
	// Only this column is the mark; password_set_by / _at are its trail (CompleteGoogleLink).
	PasswordSetTeam sql.NullInt64 `db:"password_set_team"`
}

// RestoreUntil is the end of a deleted account's restore window; ok=false for any other account or
// a window already over.
func (u User) RestoreUntil(now time.Time) (time.Time, bool) {
	if u.Status != UserDeleted || !u.PurgeAt.Valid || !u.PurgeAt.Time.After(now) {
		return time.Time{}, false
	}
	return u.PurgeAt.Time, true
}

const userColumns = `id, email, handle, public_username, password_hash, email_verified_at, is_operator, status, code_failures,
code_failures_since, code_locked_until, credential_gen, deleted_at, purge_at, password_set_team`

// Counters is a user's code-failure state as the code path reads and writes it.
func (u User) Counters() CodeCounters {
	c := CodeCounters{Failures: u.CodeFailures}
	if u.FailuresSince.Valid {
		t := u.FailuresSince.Time
		c.Since = &t
	}
	if u.LockedUntil.Valid {
		t := u.LockedUntil.Time
		c.LockedUntil = &t
	}
	return c
}

// CodeCounters mirrors platform_user.code_failures, code_failures_since, code_locked_until.
type CodeCounters struct {
	Failures    int
	Since       *time.Time
	LockedUntil *time.Time
}

// NewToken is an email_token row to insert: the caller hashed its secrets already.
type NewToken struct {
	TeamID    int64 // 0 = none
	Purpose   string
	TokenHash string
	CodeHash  string // "" = no code (hand-off)
	ExpiresAt time.Time
	// ParentSID is the root session a hand-off or sign-in code was issued from ("" = none); the
	// team session it opens carries it, and the root's sign-out expires the unused code.
	ParentSID string
}

// TeamBrief is what a letter needs to know about the team it is about.
type TeamBrief struct {
	ID        int64  `db:"id"`
	Slug      string `db:"slug"`
	Name      string `db:"name"`
	Status    string `db:"status"`
	CreatedBy int64  `db:"created_by"`
}

// MakeLetter builds the token row and the outbox letter for a user once its id is known (the code
// hash binds the user id). team is nil for a letter about no team (reset).
type MakeLetter func(userID int64, team *TeamBrief) (NewToken, Letter, error)

// UserByEmail returns the user with this (lowercase) email.
func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	u, err := s.userWhere(ctx, s.db, `email = ?`, email)
	if err == nil && (!u.Email.Valid || u.Email.String != email) {
		return User{}, ErrUserNotFound
	}
	return u, err
}

// UserByHandle returns the user with this handle.
func (s *Store) UserByHandle(ctx context.Context, handle string) (User, error) {
	return s.userWhere(ctx, s.db, `handle = ?`, handle)
}

// UserByLogin resolves a normalized email, handle or public @username with one account query. The
// handle and public-username namespaces are kept disjoint by their writers, so at most one row can
// match. Exact comparisons after the query preserve the binary identity rule across old schemas.
func (s *Store) UserByLogin(ctx context.Context, login string) (User, error) {
	if strings.Contains(login, "@") {
		return s.UserByEmail(ctx, login)
	}
	var u User
	if err := s.db.GetContext(ctx, &u, `SELECT `+userColumns+` FROM platform_user
WHERE handle = ? OR public_username = ? LIMIT 1`, login, login); err != nil {
		if isNoRows(err) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("platformstore: read login: %w", err)
	}
	if u.Handle != login {
		if !u.PublicUsername.Valid || u.PublicUsername.String != login {
			return User{}, ErrUserNotFound
		}
	}
	return u, nil
}

// UserByID returns the user with this id.
func (s *Store) UserByID(ctx context.Context, id int64) (User, error) {
	return s.userWhere(ctx, s.db, `id = ?`, id)
}

func (s *Store) userWhere(ctx context.Context, q sqlx.QueryerContext, where string, arg any) (User, error) {
	var u User
	if err := sqlx.GetContext(ctx, q, &u, `SELECT `+userColumns+` FROM platform_user WHERE `+where, arg); err != nil {
		if isNoRows(err) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("platformstore: read user: %w", err)
	}
	return u, nil
}

func lockUserByEmail(ctx context.Context, tx *sqlx.Tx, email string) (User, error) {
	var u User
	if err := tx.GetContext(ctx, &u, `SELECT `+userColumns+` FROM platform_user WHERE email = ? FOR UPDATE`, email); err != nil {
		if isNoRows(err) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("platformstore: lock user: %w", err)
	}
	if !u.Email.Valid || u.Email.String != email {
		return User{}, ErrUserNotFound
	}
	return u, nil
}

func lockUserByID(ctx context.Context, tx *sqlx.Tx, id int64) (User, error) {
	var u User
	if err := tx.GetContext(ctx, &u, `SELECT `+userColumns+` FROM platform_user WHERE id = ? FOR UPDATE`, id); err != nil {
		if isNoRows(err) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("platformstore: lock user: %w", err)
	}
	return u, nil
}

// shareUserByID reads the account FOR SHARE: the transactions that open a session take it after
// the team row and before the account's tokens, membership and sessions (lock order at DeleteTeam).
func shareUserByID(ctx context.Context, tx *sqlx.Tx, id int64) (User, error) {
	var u User
	if err := tx.GetContext(ctx, &u, `SELECT `+userColumns+` FROM platform_user WHERE id = ? FOR SHARE`, id); err != nil {
		if isNoRows(err) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("platformstore: share user: %w", err)
	}
	return u, nil
}

// inTx runs fn in a transaction, committing on nil and rolling back otherwise.
func (s *Store) inTx(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	return s.inTxWith(ctx, nil, fn)
}

// inTxFresh is inTx at READ COMMITTED: each read sees what committed before it. A transaction that
// counts a cap after the account's lock runs here (the reset letters, a team's password actions on
// one person), so the counts see every row the lock waited for. At REPEATABLE READ the first plain
// read fixes the snapshot, and one before the lock (the owner check's join, the operator check, a
// lookup by handle) leaves every count after it blind to what the requests ahead of it committed:
// requests at once would each find room under the cap.
func (s *Store) inTxFresh(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	return s.inTxWith(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, fn)
}

// deadlockTries is how many times a deadlock victim (MySQL 1213) of one of the people, join and
// password transactions is run before ErrTryAgain.
const deadlockTries = 3

// isDeadlockVictim: MySQL rolled this transaction back to break a deadlock (1213). A lock wait
// timeout (1205) is not retried: it already waited the server's full wait.
func isDeadlockVictim(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1213
}

// retryDeadlock runs run again while it is a deadlock victim, up to deadlockTries times, then
// answers ErrTryAgain. run must be one whole transaction whose closure resets what it captures and
// does nothing outside the transaction (letters only through the queue in it).
func (s *Store) retryDeadlock(run func() error) error {
	var err error
	for range deadlockTries {
		if err = run(); !isDeadlockVictim(err) {
			return err
		}
		s.deadlockVictims.Add(1)
	}
	return fmt.Errorf("%w: %w", ErrTryAgain, err)
}

// inTxRetry is inTx retried as a deadlock victim (retryDeadlock).
func (s *Store) inTxRetry(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	return s.retryDeadlock(func() error { return s.inTx(ctx, fn) })
}

// inTxFreshRetry is inTxFresh retried as a deadlock victim (retryDeadlock).
func (s *Store) inTxFreshRetry(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	return s.retryDeadlock(func() error { return s.inTxFresh(ctx, fn) })
}

func (s *Store) inTxWith(ctx context.Context, opts *sql.TxOptions, fn func(tx *sqlx.Tx) error) error {
	tx, err := s.db.BeginTxx(ctx, opts)
	if err != nil {
		return fmt.Errorf("platformstore: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("platformstore: commit: %w", err)
	}
	return nil
}

func dupKey(err error, key string) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062 && strings.Contains(me.Message, key)
}

// insertUserTx creates a user. With fixed, handle is used as is (ErrHandleTaken when held);
// otherwise handle is a base tried as base, base-2 … base-50 (those already taken skipped from one
// read), then base-<random 6>: a derived handle is always found.
// insertUserTx creates an account. terms is the terms version the person accepted now ("" = none:
// operators and team #1 accounts carry NULLs). first and last seed its name ("" = none).
//
// Handles and @usernames share one namespace (P0 §3.1): a candidate some account holds as its public
// username is skipped too. That check runs after the insert, as a locking read, so it sees a rename
// committed a moment ago and keeps UpdateProfile's lock order (handle, then public username); a hit
// deletes the row just inserted and moves on to the next candidate.
func insertUserTx(ctx context.Context, tx *sqlx.Tx, email, hash, status string, verifiedAt *time.Time, operator bool,
	handle string, fixed bool, terms, first, last string, now time.Time) (int64, string, error) {
	termsVersion, termsAt := termsColumns(terms, now)
	// try inserts one candidate: placed = false when the handle (or the @username namespace) holds it.
	try := func(cand string) (id int64, placed bool, err error) {
		res, err := tx.ExecContext(ctx, `INSERT INTO platform_user
(email, handle, password_hash, email_verified_at, is_operator, status, terms_version, terms_accepted_at, first_name, last_name, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			email, cand, hash, verifiedAt, operator, status, termsVersion, termsAt, first, last, now)
		if err != nil {
			if dupKey(err, "uq_platform_user_handle") {
				return 0, false, nil
			}
			if dupKey(err, "uq_platform_user_email") {
				return 0, false, ErrTokenInvalid // a concurrent sign-up of the same email won
			}
			return 0, false, fmt.Errorf("platformstore: insert user: %w", err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, false, fmt.Errorf("platformstore: user id: %w", err)
		}
		held, err := publicUsernameHeldTx(ctx, tx, cand)
		if err != nil {
			return 0, false, err
		}
		if held {
			if _, err := tx.ExecContext(ctx, `DELETE FROM platform_user WHERE id = ?`, id); err != nil {
				return 0, false, fmt.Errorf("platformstore: drop held handle: %w", err)
			}
			return 0, false, nil
		}
		return id, true, nil
	}
	if fixed {
		id, placed, err := try(handle)
		if err != nil {
			return 0, "", err
		}
		if !placed {
			return 0, "", ErrHandleTaken
		}
		return id, handle, nil
	}
	taken, err := takenHandlesTx(ctx, tx, handle)
	if err != nil {
		return 0, "", err
	}
	for n := 1; n <= maxHandleTries; n++ {
		cand := handle
		if n > 1 {
			cand = handle + "-" + strconv.Itoa(n)
		}
		if taken[cand] {
			continue
		}
		id, placed, err := try(cand)
		if err != nil {
			return 0, "", err
		}
		if placed {
			return id, cand, nil
		}
	}
	for i := 0; i < randomHandleTries; i++ {
		cand, err := randomHandleCandidate(handle)
		if err != nil {
			return 0, "", err
		}
		id, placed, err := try(cand)
		if err != nil {
			return 0, "", err
		}
		if placed {
			return id, cand, nil
		}
	}
	return 0, "", fmt.Errorf("platformstore: no free handle for %q", handle)
}

// insertTokenTx inserts a token row. A verify or reset letter retires the user's older live rows of
// the same purpose; hand-offs live side by side (one per target team), and so do provider sign-in
// codes (two tabs may sign in at once).
func insertTokenTx(ctx context.Context, tx *sqlx.Tx, userID int64, t NewToken, now time.Time) error {
	if t.Purpose == "handoff" && !ValidChallenge(t.CodeHash) {
		// every hand-off is bound to the browser that asked for it (ExchangeHandoff)
		return errors.New("platformstore: a hand-off needs the browser's challenge (64 hex)")
	}
	if t.Purpose != "handoff" && t.Purpose != "signin" {
		if _, err := tx.ExecContext(ctx, `UPDATE email_token SET used_at = ?
WHERE user_id = ? AND purpose = ? AND used_at IS NULL`, now, userID, t.Purpose); err != nil {
			return fmt.Errorf("platformstore: retire tokens: %w", err)
		}
	}
	var team, code, parent any
	if t.TeamID > 0 {
		team = t.TeamID
	}
	if t.CodeHash != "" {
		code = t.CodeHash
	}
	if t.ParentSID != "" {
		parent = t.ParentSID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO email_token
(user_id, team_id, purpose, token_hash, code_hash, code_attempts, expires_at, created_at, parent_sid)
VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		userID, team, t.Purpose, t.TokenHash, code, t.ExpiresAt, now, parent); err != nil {
		return fmt.Errorf("platformstore: insert token: %w", err)
	}
	return nil
}

// insertLetterTx writes the outbox row inside the caller's transaction: the letter exists exactly
// when its token does.
// termsColumns is the (terms_version, terms_accepted_at) pair for an acceptance of terms at now.
func termsColumns(terms string, now time.Time) (any, any) {
	if terms == "" {
		return nil, nil
	}
	return terms, now.UTC().Truncate(time.Second)
}

// teamLetterPayload is a team request/approval or join request/approval letter: no code, a link
// that needs no token.
type teamLetterPayload struct {
	Link     string `json:"link"`
	TeamName string `json:"team_name"`
	Slug     string `json:"slug"`
	Email    string `json:"email,omitempty"`
}

func insertTeamLetterTx(ctx context.Context, tx *sqlx.Tx, to, template string, p teamLetterPayload, now time.Time) error {
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("platformstore: letter payload: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform_email (to_email, template, payload, status, created_at)
VALUES (?, ?, ?, 'pending', ?)`, to, template, string(payload), now); err != nil {
		return fmt.Errorf("platformstore: enqueue %s letter: %w", template, err)
	}
	return nil
}

// TeamApprovedLetterTx queues the team_approved letter to the team's owner (its creator) inside the
// caller's transaction — the console's approval writes it together with review → provisioning.
// link is the team's own address, https://<slug>.<base>/.
func TeamApprovedLetterTx(ctx context.Context, tx *sqlx.Tx, teamID int64, link string, now time.Time) error {
	var row struct {
		Slug  string         `db:"slug"`
		Name  string         `db:"name"`
		Email sql.NullString `db:"email"`
	}
	if err := tx.GetContext(ctx, &row, `SELECT t.slug, t.name, u.email FROM team t
JOIN platform_user u ON u.id = t.created_by WHERE t.id = ?`, teamID); err != nil {
		if isNoRows(err) {
			return ErrTokenInvalid
		}
		return fmt.Errorf("platformstore: team owner: %w", err)
	}
	if !row.Email.Valid || row.Email.String == "" {
		return nil // an owner without an email (team #1 handles) gets no letter
	}
	return insertTeamLetterTx(ctx, tx, row.Email.String, "team_approved",
		teamLetterPayload{Link: link, TeamName: row.Name, Slug: row.Slug}, now)
}

func insertLetterTx(ctx context.Context, tx *sqlx.Tx, l Letter, now time.Time) error {
	payload, err := json.Marshal(payloadOf(l))
	if err != nil {
		return fmt.Errorf("platformstore: letter payload: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform_email (to_email, template, payload, status, created_at, team_id, invite_id)
VALUES (?, ?, ?, 'pending', ?, ?, ?)`, l.To, l.Template, string(payload), now, nullID(l.TeamID), nullID(l.InviteID)); err != nil {
		return fmt.Errorf("platformstore: enqueue letter: %w", err)
	}
	return nil
}

// nullID is NULL for zero.
func nullID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// ResetLetterWindow is the window of the reset letters' caps (resetRoomTx). A reset link lives at
// least this long (platformauth.ResetTTL, pinned by its test): a cap still counting letters whose
// links had died would leave the person no live link to reset by until the window moved on.
const ResetLetterWindow = time.Hour

// resetRoomTx answers whether the account's address has room for one more reset letter, and the
// time to send it at: the caps of the reset paths (RequestPasswordReset, SendMemberReset). The
// caller holds the account FOR UPDATE inside inTxFresh, so the counts see every letter committed
// before the lock. Two caps over the last ResetLetterWindow (perChange <= 0: none):
//   - perChange letters sent after the account's last password change. Every password write
//     expires each unused reset link (changeCredentialsTx: own, an owner's set, the master
//     password, a reset by letter), so a letter from before it holds no live link and no place here:
//     else a stranger's three «forgot password», then an owner's set, would leave the person no
//     live link for the rest of the hour. Each new letter retires the one before (insertTokenTx)
//     and wrong codes burn none, so while this cap is full the latest letter's link is live.
//   - twice perChange letters in all, whatever changed: a change frees the places once a window,
//     not each time. Else whoever knows the password (an owner who set it) could change it over and
//     over and send a letter after each.
//
// The window full and then one more password write leaves no live link until the window's oldest
// letter is an hour old: that takes letters on both sides of a change and a second change.
// The letter goes at now, or just after the last change when now is not after it (sendResetLetterTx):
// now was read before the lock, and a request that waited for a change lands after it, so it counts.
// Invites, verify and join letters never take a reset's place: a stranger team inviting a marked
// person's address must not keep the mark on by leaving no letter to reset by. The other letters
// still count the resets (lettersSinceTx).
func resetRoomTx(ctx context.Context, tx *sqlx.Tx, u User, now time.Time, perChange int) (time.Time, bool, error) {
	var changed sql.NullTime
	if err := tx.GetContext(ctx, &changed, `SELECT password_changed_at FROM platform_user WHERE id = ? FOR UPDATE`, u.ID); err != nil {
		return time.Time{}, false, fmt.Errorf("platformstore: last password change: %w", err)
	}
	at := now.UTC().Truncate(time.Millisecond) // DATETIME(3): stored as compared
	if changed.Valid && !at.After(changed.Time) {
		at = changed.Time.UTC().Add(time.Millisecond)
	}
	if perChange <= 0 {
		return at, true, nil
	}
	var n struct {
		Window int `db:"in_window"`
		Since  int `db:"since_change"`
	}
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) AS in_window, COALESCE(SUM(? IS NULL OR created_at > ?), 0) AS since_change
FROM platform_email WHERE to_email = ? AND template = 'reset' AND created_at > ?`,
		changed, changed, u.Email.String, at.Add(-ResetLetterWindow)); err != nil {
		return time.Time{}, false, fmt.Errorf("platformstore: count reset letters: %w", err)
	}
	return at, n.Since < perChange && n.Window < 2*perChange, nil
}

// sendResetLetterTx queues a reset letter at the time resetRoomTx gave. A letter it moved past the
// last change keeps its link alive as long past now as it moved, so the link still outlives the
// letter's place in the caps' window.
func sendResetLetterTx(ctx context.Context, tx *sqlx.Tx, u User, mk MakeLetter, now, at time.Time) error {
	late := at.Sub(now)
	if late > 0 {
		inner := mk
		mk = func(userID int64, team *TeamBrief) (NewToken, Letter, error) {
			tok, l, err := inner(userID, team)
			tok.ExpiresAt = tok.ExpiresAt.Add(late)
			return tok, l, err
		}
	}
	return sendLetterTx(ctx, tx, u.ID, nil, u.Email.String, mk, at)
}

// lettersSinceTx is the per-address count of the account and invite letters' hourly caps. It does
// not count email_add: a stranger's own account adding someone else's address must not take that
// address's invites away (Codex #182 pass 3, no. 2). The add-email cap counts every kind
// (RequestEmailAdd).
func lettersSinceTx(ctx context.Context, tx *sqlx.Tx, email string, since time.Time) (int, error) {
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM platform_email
WHERE to_email = ? AND template IN ('verify','join_code','invite','reset','restore','password_changed') AND created_at > ?`,
		email, since); err != nil {
		return 0, fmt.Errorf("platformstore: count letters: %w", err)
	}
	return n, nil
}

func sendLetterTx(ctx context.Context, tx *sqlx.Tx, userID int64, team *TeamBrief, to string, mk MakeLetter, now time.Time) error {
	tok, l, err := mk(userID, team)
	if err != nil {
		return err
	}
	// The token belongs to the locked account, so its letter always goes to that account's stored
	// address, never a lookup spelling supplied by the request.
	l.To = to
	if err := insertTokenTx(ctx, tx, userID, tok, now); err != nil {
		return err
	}
	return insertLetterTx(ctx, tx, l, now)
}

// SlugTaken reports whether a workspace address is held: by a team that is not an expired pending
// one, or by a retired slug. A retired slug (renamed or wiped team) stays held for good, after its
// redirect window too: only an operator deleting its team_slug_history row frees it.
func (s *Store) SlugTaken(ctx context.Context, slug string, now time.Time) (bool, error) {
	var n int
	if err := s.db.GetContext(ctx, &n, `SELECT
 (SELECT COUNT(*) FROM team WHERE slug = ? AND NOT (status = 'pending' AND pending_expires_at IS NOT NULL AND pending_expires_at < ?))
 + (SELECT COUNT(*) FROM team_slug_history WHERE slug = ?)`, slug, now, slug); err != nil {
		return false, fmt.Errorf("platformstore: slug taken: %w", err)
	}
	return n > 0, nil
}

// SignUpParams is one sheet submission. The caller validated every field and hashed the password.
type SignUpParams struct {
	Email, PasswordHash, TeamName, Slug, HandleBase string
	Now                                             time.Time
	PendingTTL                                      time.Duration
	MaxLettersPerHour                               int
	// PasswordMatches checks the typed password against an account's stored hash. "" must cost the
	// same as a real check and answer false (the caller compares against a dummy hash).
	PasswordMatches func(hash string) bool
	Letter          MakeLetter
	// TermsVersion is the terms version the person accepted on this sheet; stored on a new or
	// re-keyed pending account.
	TermsVersion string
	// Logo is the new team's logo, already processed (nil = none); stored with the team.
	Logo *TeamLogo
	// Brand is the new team's brand, already normalised (nil or empty = no row); stored with the team,
	// updated_by = the person signing up.
	Brand *TeamBrand
	// FirstName and LastName are the name typed on the sheet, split and checked ("" = none); they
	// name a new account and rename a still-pending one, never an active one.
	FirstName, LastName string
	// RestoreLetter builds the restore letter a deleted account's email gets instead of a sign-up
	// (nil = none).
	RestoreLetter MakeLetter
}

// SignUpResult says what happened; the client sees the same empty answer either way.
type SignUpResult struct {
	Created bool  // a team and a letter were created
	UserID  int64 // the user the letter went to (0 when nothing was created)
	TeamID  int64
	Reason  string // why nothing was created (audit only)
}

// SignUp registers a person and a pending team and queues ONE verify letter, in one transaction.
//
// A pending (unverified) email signing up again replaces its pending teams; its password only when
// the typed one matches or no verify letter of it is still live (a stranger cannot re-key a sign-up
// in progress). An active account gets a new team only when the typed password is its password
// (there is no cap on own teams: only the operator's approval limits); otherwise nothing happens.
// ErrSlugTaken when the address is held — also for the pending owner of that address unless the
// typed password is its password. A replaced or expired pending team goes with its logo and brand.
func (s *Store) SignUp(ctx context.Context, p SignUpParams) (SignUpResult, error) {
	var res SignUpResult
	var plannedExpired []int64
	extra := func(ctx context.Context) ([]int64, error) {
		var ids []int64
		if err := s.db.SelectContext(ctx, &ids, `SELECT id FROM team
WHERE slug = ? AND status = 'pending' AND pending_expires_at < ? ORDER BY id`, p.Slug, p.Now); err != nil {
			return nil, fmt.Errorf("platformstore: plan expired pending team lock: %w", err)
		}
		plannedExpired = append(plannedExpired[:0], ids...)
		return ids, nil
	}
	err := s.withPendingAccountTeamLocks(ctx, p.Email, extra, func(tx *sqlx.Tx) error {
		// The address first, before anything that depends on the email: a taken address answers the
		// same for a known and an unknown email, so it never tells whether an account exists.
		var actualExpired []int64
		if err := tx.SelectContext(ctx, &actualExpired, `SELECT id FROM team
WHERE slug = ? AND status = 'pending' AND pending_expires_at < ? ORDER BY id`, p.Slug, p.Now); err != nil {
			return fmt.Errorf("platformstore: validate expired pending team lock: %w", err)
		}
		if !plannedTeamIDsContain(plannedExpired, actualExpired) {
			return errPendingTeamSetChanged
		}
		if _, err := deletePendingTeamsTx(ctx, tx, `slug = ? AND status = 'pending' AND pending_expires_at < ?`,
			p.Slug, p.Now); err != nil {
			return fmt.Errorf("platformstore: drop expired pending team: %w", err)
		}
		return nil
	}, func(tx *sqlx.Tx, u User, userErr error) error {
		res = SignUpResult{}
		// A retired slug is held for good, past its redirect window (see SlugTaken).
		var held int
		if err := tx.GetContext(ctx, &held, `SELECT
 (SELECT COUNT(*) FROM team WHERE slug = ?) + (SELECT COUNT(*) FROM team_slug_history WHERE slug = ?)`,
			p.Slug, p.Slug); err != nil {
			return fmt.Errorf("platformstore: slug held: %w", err)
		}
		if held > 0 {
			// A pending user re-signing up for its own pending address, with its password, gets it back
			// below. Everyone else — the same email with another password included — hears "taken",
			// after the same password check, so the answer and its cost never single the email out.
			var own struct {
				Email string `db:"email"`
				Hash  string `db:"password_hash"`
			}
			err := tx.GetContext(ctx, &own, `SELECT u.email, u.password_hash FROM team t JOIN platform_user u ON u.id = t.created_by
WHERE t.slug = ? AND t.status = 'pending' AND u.email = ? AND u.status = 'pending' LIMIT 1`, p.Slug, p.Email)
			if err != nil && !isNoRows(err) {
				return fmt.Errorf("platformstore: slug owner: %w", err)
			}
			matches := false
			if p.PasswordMatches != nil {
				// An unknown email still validates against the caller's dummy hash: the taken-slug
				// answer cannot reveal whether the address has an account by skipping PBKDF2.
				matches = p.PasswordMatches(own.Hash)
			}
			if own.Email != p.Email || !matches {
				return ErrSlugTaken
			}
		}
		u, err := lockUserByEmail(ctx, tx, p.Email)
		matches := false
		if p.PasswordMatches != nil {
			// User{} has an empty hash on a miss; the service's matcher turns that into the
			// same dummy PBKDF2 validation a malformed/unusable stored hash receives.
			matches = p.PasswordMatches(u.PasswordHash)
		}
		n, countErr := lettersSinceTx(ctx, tx, p.Email, p.Now.Add(-time.Hour))
		if countErr != nil {
			return countErr
		}
		if n >= p.MaxLettersPerHour {
			res.Reason = "letter_cap"
			return nil
		}
		var uid int64
		switch {
		case errors.Is(userErr, ErrUserNotFound):
			uid, _, err = insertUserTx(ctx, tx, p.Email, p.PasswordHash, UserPending, nil, false, p.HandleBase, false, p.TermsVersion,
				p.FirstName, p.LastName, p.Now)
			if errors.Is(err, ErrTokenInvalid) {
				res.Reason = "race"
				return nil
			}
			if err != nil {
				return err
			}
		case userErr != nil:
			return userErr
		case u.Status == UserPending:
			uid = u.ID
			if !matches {
				var live int
				if err := tx.GetContext(ctx, &live, `SELECT COUNT(*) FROM email_token
WHERE user_id = ? AND purpose IN ('verify','verify_join') AND used_at IS NULL AND expires_at > ?`, uid, p.Now); err != nil {
					return fmt.Errorf("platformstore: live verify letters: %w", err)
				}
				if live > 0 {
					res.Reason = "pending_password_mismatch"
					return nil
				}
			}
			termsVersion, termsAt := termsColumns(p.TermsVersion, p.Now)
			if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET password_hash = ?,
terms_version = COALESCE(?, terms_version), terms_accepted_at = COALESCE(?, terms_accepted_at) WHERE id = ?`,
				p.PasswordHash, termsVersion, termsAt, uid); err != nil {
				return fmt.Errorf("platformstore: replace pending password: %w", err)
			}
			if p.FirstName != "" || p.LastName != "" {
				// The sheet typed again names the account again: nobody has signed in to it yet.
				if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET first_name = ?, last_name = ? WHERE id = ?`,
					p.FirstName, p.LastName, uid); err != nil {
					return fmt.Errorf("platformstore: rename pending account: %w", err)
				}
			}
			if _, err := deletePendingTeamsTx(ctx, tx, `created_by = ? AND status = 'pending'`, uid); err != nil {
				return fmt.Errorf("platformstore: drop pending teams: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM platform_join_intent WHERE user_id = ?`, uid); err != nil {
				return fmt.Errorf("platformstore: clear join intent: %w", err)
			}
		case u.Status == UserActive:
			if !matches {
				res.Reason = "existing_account"
				return nil
			}
			if teamSetElsewhere(u, 0) != nil {
				// The typed password is the one a team owner set and knows: no new team for it.
				res.Reason = "password_set_by_team"
				return nil
			}
			uid = u.ID
		case u.Status == UserDeleted:
			// A deleted account's email stays reserved: no new account and no team. While its window
			// runs, the inbox gets the restore letter instead (when it was deleted, until when it can
			// come back), under the same hourly cap; the answer is the same empty one either way.
			res.Reason = "deleted"
			if _, ok := u.RestoreUntil(p.Now); ok && !u.IsOperator {
				if err := restoreLetterTx(ctx, tx, u, p.RestoreLetter, true, p.Now); err != nil {
					return err
				}
				res.UserID = u.ID
			}
			return nil
		default:
			res.Reason = "disabled"
			return nil
		}

		r, err := tx.ExecContext(ctx, `INSERT INTO team (slug, name, status, pending_expires_at, created_by, created_at)
VALUES (?, ?, 'pending', ?, ?, ?)`, p.Slug, p.TeamName, p.Now.Add(p.PendingTTL), uid, p.Now)
		if err != nil {
			if dupKey(err, "uq_team_slug") {
				return ErrSlugTaken
			}
			return fmt.Errorf("platformstore: insert team: %w", err)
		}
		tid, err := r.LastInsertId()
		if err != nil {
			return fmt.Errorf("platformstore: team id: %w", err)
		}
		if err := putTeamLogoTx(ctx, tx, tid, p.Logo); err != nil {
			return err
		}
		if err := putTeamBrandTx(ctx, tx, tid, p.Brand, uid); err != nil {
			return err
		}
		team := &TeamBrief{ID: tid, Slug: p.Slug, Name: p.TeamName, Status: "pending", CreatedBy: uid}
		to := p.Email
		if u.Email.Valid {
			to = u.Email.String
		}
		if err := sendLetterTx(ctx, tx, uid, team, to, p.Letter, p.Now); err != nil {
			return err
		}
		res = SignUpResult{Created: true, UserID: uid, TeamID: tid}
		return nil
	})
	return res, err
}

// ResendVerification queues a fresh verify letter for a pending account's latest live pending team.
// It reports whether a letter was queued (false: unknown, verified, no team, or the hourly cap).
func (s *Store) ResendVerification(ctx context.Context, email string, now time.Time, maxPerHour int, mk MakeLetter) (bool, error) {
	sent := false
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		u, err := lockUserByEmail(ctx, tx, email)
		if errors.Is(err, ErrUserNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.Status == UserDisabled || u.Status == UserDeleted {
			return nil
		}
		// A pending account, or a verified one adding a team: its newest live pending team.
		var team TeamBrief
		err = tx.GetContext(ctx, &team, `SELECT id, slug, name, status, created_by FROM team
WHERE created_by = ? AND status = 'pending' AND pending_expires_at > ? ORDER BY id DESC LIMIT 1`, u.ID, now)
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("platformstore: pending team: %w", err)
		}
		n, err := lettersSinceTx(ctx, tx, email, now.Add(-time.Hour))
		if err != nil {
			return err
		}
		if n >= maxPerHour {
			return nil
		}
		if err := sendLetterTx(ctx, tx, u.ID, &team, u.Email.String, mk, now); err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
}

// RequestPasswordReset queues a reset letter for an active account under the address's reset caps
// (resetRoomTx: maxPerHour since its last password change, twice that in the window). It reports
// whether one was queued.
func (s *Store) RequestPasswordReset(ctx context.Context, email string, now time.Time, maxPerHour int, mk MakeLetter) (bool, error) {
	sent := false
	err := s.inTxFresh(ctx, func(tx *sqlx.Tx) error {
		sent = false
		u, err := lockUserByEmail(ctx, tx, email)
		if errors.Is(err, ErrUserNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive {
			return nil
		}
		at, room, err := resetRoomTx(ctx, tx, u, now, maxPerHour)
		if err != nil {
			return err
		}
		if !room {
			return nil
		}
		if err := sendResetLetterTx(ctx, tx, u, mk, now, at); err != nil {
			return err
		}
		sent = true
		return nil
	})
	return sent, err
}

// OperatorSync is what SyncOperators did: how many accounts it created, and the handles of listed
// accounts it held back from operator (a team owner set the password: the mark, teamSetElsewhere)
// until a reset by letter or code (PromoteListedOperator).
type OperatorSync struct {
	Created int
	Held    []string
}

// SyncOperators makes is_operator match the list: a listed email without an account gets an active
// user with an unusable password (the owner sets it through reset) and no team; a listed account
// whose password a team owner set (password_set_team) is not made an operator — that owner knows the
// password, and an operator's password opens the console — until a reset by letter or code clears
// the mark (PromoteListedOperator); everyone else is 0, and an account no longer listed (or held)
// loses its console sessions and authenticator app.
func (s *Store) SyncOperators(ctx context.Context, emails []string, now time.Time, unusable func() (string, error),
	handleBase func(email string) string) (OperatorSync, error) {
	var out OperatorSync
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		out = OperatorSync{}
		for _, e := range emails {
			_, err := lockUserByEmail(ctx, tx, e)
			if err == nil {
				continue
			}
			if !errors.Is(err, ErrUserNotFound) {
				return err
			}
			h, err := unusable()
			if err != nil {
				return err
			}
			if _, _, err := insertUserTx(ctx, tx, e, h, UserActive, nil, true, handleBase(e), false, "", "", "", now); err != nil {
				return fmt.Errorf("platformstore: operator account: %w", err)
			}
			out.Created++
		}
		if len(emails) == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET is_operator = 0 WHERE is_operator <> 0`); err != nil {
				return fmt.Errorf("platformstore: sync operators: %w", err)
			}
			return dropRemovedOperatorAccessTx(ctx, tx, now)
		}
		q, args, err := sqlx.In(`SELECT handle FROM platform_user
WHERE email IS NOT NULL AND email IN (?) AND password_set_team IS NOT NULL ORDER BY id`, emails)
		if err != nil {
			return fmt.Errorf("platformstore: held operators: %w", err)
		}
		if err := tx.SelectContext(ctx, &out.Held, q, args...); err != nil {
			return fmt.Errorf("platformstore: held operators: %w", err)
		}
		q, args, err = sqlx.In(`UPDATE platform_user
SET is_operator = CASE WHEN email IS NOT NULL AND email IN (?) AND password_set_team IS NULL THEN 1 ELSE 0 END`, emails)
		if err != nil {
			return fmt.Errorf("platformstore: sync operators: %w", err)
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return fmt.Errorf("platformstore: sync operators: %w", err)
		}
		return dropRemovedOperatorAccessTx(ctx, tx, now)
	})
	return out, err
}

// PromoteListedOperator makes the account an operator after a reset by letter or code cleared the
// mark SyncOperators held it back for. The caller checked that email is on the operator list; the
// account must still have that email, be active and carry no mark. Answers whether it changed.
func (s *Store) PromoteListedOperator(ctx context.Context, userID int64, email string) (bool, error) {
	r, err := s.db.ExecContext(ctx, `UPDATE platform_user SET is_operator = 1
WHERE id = ? AND email = ? AND status = 'active' AND password_set_team IS NULL AND is_operator = 0`, userID, email)
	if err != nil {
		return false, fmt.Errorf("platformstore: promote operator: %w", err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("platformstore: promote operator: %w", err)
	}
	return n == 1, nil
}

// AuditAuth records one identity event. detail must never carry a code, a token or a password.
func (s *Store) AuditAuth(ctx context.Context, actorUserID, teamID int64, action string, detail map[string]string, ip string) error {
	var actor, team, det, ipv any
	if actorUserID > 0 {
		actor = actorUserID
	}
	if teamID > 0 {
		team = teamID
	}
	if len(detail) > 0 {
		b, err := json.Marshal(detail)
		if err != nil {
			return fmt.Errorf("platformstore: audit detail: %w", err)
		}
		det = string(b)
	}
	if ip != "" {
		if len(ip) > 45 {
			ip = ip[:45]
		}
		ipv = ip
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO platform_audit (actor_user_id, team_id, action, detail, ip, created_at)
VALUES (?, ?, ?, ?, ?, UTC_TIMESTAMP(3))`, actor, team, action, det, ipv); err != nil {
		return fmt.Errorf("platformstore: audit: %w", err)
	}
	return nil
}

// Revoking the console parent also invalidates its outstanding entry codes and
// team sessions, even if the account is later listed again without a new login.
func dropRemovedOperatorAccessTx(ctx context.Context, tx *sqlx.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE platform_user u JOIN user_session s ON s.user_id = u.id
SET s.revoked_at = ? WHERE u.is_operator = 0 AND s.aud = 'console' AND s.revoked_at IS NULL`, now); err != nil {
		return fmt.Errorf("platformstore: revoke removed operators' consoles: %w", err)
	}
	var ids []int64
	if err := tx.SelectContext(ctx, &ids, `SELECT user_id FROM operator_totp
UNION SELECT user_id FROM operator_recovery_code
UNION SELECT user_id FROM operator_second_step WHERE used_at IS NULL`); err != nil {
		return fmt.Errorf("platformstore: operator apps: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	q, args, err := sqlx.In(`SELECT id FROM platform_user WHERE id IN (?) AND is_operator <> 0`, ids)
	if err != nil {
		return fmt.Errorf("platformstore: operator apps: %w", err)
	}
	var keep []int64
	if err := tx.SelectContext(ctx, &keep, q, args...); err != nil {
		return fmt.Errorf("platformstore: operator apps: %w", err)
	}
	listed := make(map[int64]bool, len(keep))
	for _, id := range keep {
		listed[id] = true
	}
	for _, id := range ids {
		if listed[id] {
			continue
		}
		if err := dropOperatorAppTx(ctx, tx, id, now); err != nil {
			return err
		}
	}
	return nil
}
