package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
)

// SessionActive reports whether the session exists and is not revoked, and neither is the row it was
// opened under (parent_sid: a root, a console, or the team session a bridged root came from). An
// unknown sid is not active (a token whose session row is gone is refused), and so is one whose
// parent row is gone: an operator's team session lives no longer than its console session.
func (s *Store) SessionActive(ctx context.Context, sid string) (bool, error) {
	if sid == "" {
		return false, nil
	}
	var n int
	if err := s.db.GetContext(ctx, &n, `SELECT COUNT(*) FROM user_session s
LEFT JOIN user_session h ON h.sid = s.parent_sid AND h.user_id = s.user_id
WHERE s.sid = ? AND s.revoked_at IS NULL AND (s.parent_sid IS NULL OR (h.sid IS NOT NULL AND h.revoked_at IS NULL))`, sid); err != nil {
		return false, fmt.Errorf("platformstore: session: %w", err)
	}
	return n > 0, nil
}

// SessionChain is the device chain of one of the user's sessions, COALESCE(parent_sid, sid), revoked
// or not (a sign-out of the device ends what is left of it). ok=false when the user has no such
// session.
func (s *Store) SessionChain(ctx context.Context, sid string, userID int64) (string, bool, error) {
	if sid == "" || userID <= 0 {
		return "", false, nil
	}
	var chains []string
	if err := s.db.SelectContext(ctx, &chains, `SELECT COALESCE(parent_sid, sid) FROM user_session WHERE sid = ? AND user_id = ?`,
		sid, userID); err != nil {
		return "", false, fmt.Errorf("platformstore: session chain: %w", err)
	}
	if len(chains) == 0 {
		return "", false, nil
	}
	return chains[0], true, nil
}

// Devices (P0 §3.3): a device is a session chain, COALESCE(parent_sid, sid) — a root session and the
// team sessions handed off from it, or a team session opened on its own.

const (
	// maxUserAgentRunes and maxSessionIP are the widths of user_session.user_agent and ip.
	maxUserAgentRunes = 255
	maxSessionIP      = 45
	// TouchEvery: a session's last_seen_at moves at most this often.
	TouchEvery = 5 * time.Minute
	// touchesMax bounds the in-process map of recent touches.
	touchesMax = 50000
	// ClientRetention: a session dead longer than this forgets its ip and user agent.
	ClientRetention = 30 * 24 * time.Hour
	// ForgetBatch bounds one ForgetSessionClients statement (fewer cleared: nothing is left).
	ForgetBatch = 1000
)

type sessionClientKey struct{}

// SessionClient is the device a request comes from: its User-Agent and its client IP.
type SessionClient struct {
	UserAgent string
	IP        string
}

// WithSessionClient carries the request's device into the store: a session opened with this ctx
// records it.
func WithSessionClient(ctx context.Context, c SessionClient) context.Context {
	return context.WithValue(ctx, sessionClientKey{}, c)
}

// sessionClientArgs are the user_agent and ip values of a new session (NULL for unknown). The user
// agent becomes valid UTF-8 without control characters, cut to 255 characters (a longer one, as
// in-app browsers send, would fail a strict INSERT and with it the sign-in); an ip longer than 45
// bytes, or the "unknown" of a request without one, is not stored.
func sessionClientArgs(ctx context.Context) (ua, ip any) {
	c, _ := ctx.Value(sessionClientKey{}).(SessionClient)
	if v := cleanUserAgent(c.UserAgent); v != "" {
		ua = v
	}
	if v := strings.TrimSpace(c.IP); v != "" && v != "unknown" && len(v) <= maxSessionIP {
		ip = v
	}
	return ua, ip
}

func cleanUserAgent(raw string) string {
	raw = strings.ToValidUTF8(raw, "")
	var b strings.Builder
	n := 0
	for _, r := range raw {
		if n == maxUserAgentRunes {
			break
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// sessionTouches remembers when this process last moved each session's last_seen_at, so a session
// costs one UPDATE per TouchEvery per instance rather than one per edge-cache miss.
type sessionTouches struct {
	mu sync.Mutex
	at map[string]time.Time
}

func newSessionTouches() *sessionTouches { return &sessionTouches{at: map[string]time.Time{}} }

// due reports whether sid was not touched within TouchEvery and marks it touched now.
func (t *sessionTouches) due(sid string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.at[sid]; ok && now.Sub(last) < TouchEvery && !now.Before(last) {
		return false
	}
	if len(t.at) >= touchesMax {
		for k, last := range t.at {
			if now.Sub(last) >= TouchEvery {
				delete(t.at, k)
			}
		}
		if len(t.at) >= touchesMax {
			t.at = map[string]time.Time{}
		}
	}
	t.at[sid] = now
	return true
}

// TouchSession moves a live session's last_seen_at to now when it is TouchEvery or more behind.
// The edge calls it after a cache miss found the session live; the root host calls it on its
// own reads. An unknown or revoked sid changes nothing.
func (s *Store) TouchSession(ctx context.Context, sid string, now time.Time) error {
	if sid == "" {
		return nil
	}
	now = now.UTC()
	if s.touch != nil && !s.touch.due(sid, now) {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE user_session SET last_seen_at = ?
WHERE sid = ? AND revoked_at IS NULL AND last_seen_at < ?`, now, sid, now.Add(-TouchEvery)); err != nil {
		return fmt.Errorf("platformstore: touch session: %w", err)
	}
	return nil
}

// SessionLiveness is when an unrevoked session stops being live: a root session created at or
// before RootNotBefore (its absolute lifetime), a team session at or before TeamNotBefore (its
// token's lifetime; a team token is never renewed). Console sessions are never devices, but a
// console session created at or before ConsoleNotBefore (its token's fixed lifetime) is no head a
// hand-off may still lean on (headLive). A zero value counts every session live.
type SessionLiveness struct {
	RootNotBefore    time.Time
	TeamNotBefore    time.Time
	ConsoleNotBefore time.Time
}

// headLive: the session a hand-off was issued from (a root or a console session) is still within
// its own lifetime, so the session the code opens can lean on it.
func (l SessionLiveness) headLive(aud string, created time.Time) bool {
	if aud == SessionConsole {
		return created.After(l.ConsoleNotBefore)
	}
	return l.live(aud, created)
}

func (l SessionLiveness) live(aud string, created time.Time) bool {
	switch aud {
	case SessionRoot:
		return created.After(l.RootNotBefore)
	case SessionTeam:
		return created.After(l.TeamNotBefore)
	default:
		return false
	}
}

// LiveSession is one live session of a device.
type LiveSession struct {
	SID        string
	Chain      string
	Aud        string
	CreatedAt  time.Time
	LastSeenAt time.Time
	UserAgent  string
	IP         string
}

type liveSessionRow struct {
	SID        string         `db:"sid"`
	Chain      string         `db:"chain"`
	Aud        string         `db:"aud"`
	CreatedAt  time.Time      `db:"created_at"`
	LastSeenAt time.Time      `db:"last_seen_at"`
	UserAgent  sql.NullString `db:"user_agent"`
	IP         sql.NullString `db:"ip"`
}

// LiveSessions lists the user's live root and team sessions (unrevoked, within l), oldest first.
func (s *Store) LiveSessions(ctx context.Context, userID int64, l SessionLiveness) ([]LiveSession, error) {
	if userID <= 0 {
		return nil, nil
	}
	var rows []liveSessionRow
	if err := s.db.SelectContext(ctx, &rows, `SELECT sid, COALESCE(parent_sid, sid) AS chain, aud, created_at, last_seen_at,
user_agent, ip FROM user_session
WHERE user_id = ? AND revoked_at IS NULL
  AND ((aud = 'root' AND created_at > ?) OR (aud = 'team' AND created_at > ?))
ORDER BY created_at, sid`, userID, l.RootNotBefore.UTC(), l.TeamNotBefore.UTC()); err != nil {
		return nil, fmt.Errorf("platformstore: live sessions: %w", err)
	}
	out := make([]LiveSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, LiveSession{SID: r.SID, Chain: r.Chain, Aud: r.Aud, CreatedAt: r.CreatedAt, LastSeenAt: r.LastSeenAt,
			UserAgent: r.UserAgent.String, IP: r.IP.String})
	}
	return out, nil
}

// DevicesSignedOut is a committed sign-out of devices: the ended sessions (for the edge cache) and
// how many live devices they were.
type DevicesSignedOut struct {
	SIDs    []string
	Devices int
}

// AccountSignedOut is a full-account sign-out: every session id for edge-cache invalidation and
// the handle whose legacy team-one tokens must re-check credential_gen.
type AccountSignedOut struct {
	Valid  bool
	Handle string
	Gen    int64
	SIDs   []string
}

// AccountSignOut identifies the exact platform session presented to the public sign-out RPC.
type AccountSignOut struct {
	UserID   int64
	SID      string
	TeamID   int64
	Audience string
	Operator bool
}

// signOutShapeOK: the token's claims can name a platform session at all (team token ⇔ team id; an
// operator flag only on a team token; root, team or console audience).
func signOutShapeOK(p AccountSignOut) bool {
	return p.UserID > 0 && p.SID != "" &&
		(p.Audience == SessionTeam) == (p.TeamID > 0) &&
		(!p.Operator || p.Audience == SessionTeam) &&
		(p.Audience == SessionTeam || p.Audience == SessionRoot || p.Audience == SessionConsole)
}

// lockPresentedSessionTx locks, in this order, the account (FOR UPDATE), for an ordinary team token
// its active membership, and the presented session, and returns the account and the session's device
// chain COALESCE(parent_sid, sid). ok=false when the token no longer stands for a live session of an
// active account (and, for a team token, of an active member): a sign-out then changes nothing, so a
// stale or removed-member token never ends sessions opened after it (the client signs out after a
// leave with the token the leave just revoked).
func lockPresentedSessionTx(ctx context.Context, tx *sqlx.Tx, p AccountSignOut) (User, string, bool, error) {
	u, err := lockUserByID(ctx, tx, p.UserID)
	if errors.Is(err, ErrUserNotFound) {
		return User{}, "", false, nil
	}
	if err != nil {
		return User{}, "", false, err
	}
	if u.Status != UserActive || ((p.Operator || p.Audience == SessionConsole) && !u.IsOperator) {
		return User{}, "", false, nil
	}
	if p.Audience == SessionTeam && !p.Operator {
		var members []int64
		if err := tx.SelectContext(ctx, &members, `SELECT user_id FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active' FOR UPDATE`, p.TeamID, p.UserID); err != nil {
			return User{}, "", false, fmt.Errorf("platformstore: sign-out membership: %w", err)
		}
		if len(members) == 0 {
			return User{}, "", false, nil
		}
	}
	var chains []string
	if p.Audience == SessionTeam {
		err = tx.SelectContext(ctx, &chains, `SELECT COALESCE(parent_sid, sid) FROM user_session
WHERE sid = ? AND user_id = ? AND team_id = ? AND aud = ? AND revoked_at IS NULL FOR UPDATE`,
			p.SID, p.UserID, p.TeamID, p.Audience)
	} else {
		err = tx.SelectContext(ctx, &chains, `SELECT COALESCE(parent_sid, sid) FROM user_session
WHERE sid = ? AND user_id = ? AND team_id IS NULL AND aud = ? AND revoked_at IS NULL FOR UPDATE`,
			p.SID, p.UserID, p.Audience)
	}
	if err != nil {
		return User{}, "", false, fmt.Errorf("platformstore: sign-out session: %w", err)
	}
	if len(chains) == 0 {
		// A token a rights change ended is still signed out: it can never be swapped (D1).
		if _, err := tx.ExecContext(ctx, `UPDATE user_session SET rights_revoked_at = NULL
WHERE sid = ? AND user_id = ? AND rights_revoked_at IS NOT NULL`, p.SID, p.UserID); err != nil {
			return User{}, "", false, fmt.Errorf("platformstore: sign-out: clear rights mark: %w", err)
		}
		return User{}, "", false, nil
	}
	return u, chains[0], true, nil
}

// SignOutAccount requires the presented session, active account and (for an ordinary team token)
// active membership under the same transaction that ends every session and advances credential_gen.
// A stale, revoked or removed-member token returns Valid=false and changes nothing. Platform tokens
// die through their session rows; legacy grbpwr tokens, which have no session id, die through the
// generation change. The public log out no longer calls it (SignOutDevice): it is the «everywhere»
// sign-out, kept for a caller that asks for it.
func (s *Store) SignOutAccount(ctx context.Context, p AccountSignOut, now time.Time) (AccountSignedOut, error) {
	if !signOutShapeOK(p) {
		return AccountSignedOut{}, nil
	}
	var out AccountSignedOut
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		out = AccountSignedOut{}
		u, _, ok, err := lockPresentedSessionTx(ctx, tx, p)
		if err != nil || !ok {
			return err
		}
		c, err := changeCredentialsTx(ctx, tx, p.UserID, "", now)
		if err != nil {
			return err
		}
		out = AccountSignedOut{Valid: true, Handle: u.Handle, Gen: c.Gen, SIDs: c.SIDs}
		return nil
	})
	if err != nil {
		return AccountSignedOut{}, err
	}
	return out, nil
}

// SignOutLegacy is log out with a legacy grbpwr team #1 token (sub = handle, cg = gen). Such a token
// names no session, so there is no device to end on its own: it signs the whole linked account out
// (changeCredentialsTx: credential_gen + 1, so every legacy token of the handle fails the edge's
// generation check; every session revoked; every unused code and Google connect in flight ended).
// Valid=false and nothing changes when the handle has no account linked to team #1 (its legacy
// tokens have no generation to advance), the account is not active, or gen is not its current
// generation: a token that is already dead never ends what was opened after it. Lock order as every
// sign-out: the account first.
func (s *Store) SignOutLegacy(ctx context.Context, handle string, gen int64, now time.Time) (AccountSignedOut, error) {
	handle = strings.TrimSpace(handle)
	if handle == "" || len(handle) > 64 || gen < 0 {
		return AccountSignedOut{}, nil
	}
	var out AccountSignedOut
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		out = AccountSignedOut{}
		// The account LegacyCredGen reads the generation of: the platform user of this handle that is
		// a member of team #1.
		var ids []int64
		if err := tx.SelectContext(ctx, &ids, `SELECT u.id
FROM platform_user u JOIN team_member m ON m.user_id = u.id AND m.team_id = 1
WHERE u.handle = ?`, handle); err != nil {
			return fmt.Errorf("platformstore: legacy sign-out account: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		u, err := lockUserByID(ctx, tx, ids[0])
		if errors.Is(err, ErrUserNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive || u.CredGen != gen {
			return nil
		}
		c, err := changeCredentialsTx(ctx, tx, u.ID, "", now)
		if err != nil {
			return err
		}
		out = AccountSignedOut{Valid: true, Handle: u.Handle, Gen: c.Gen, SIDs: c.SIDs}
		return nil
	})
	if err != nil {
		return AccountSignedOut{}, err
	}
	return out, nil
}

// DeviceSignedOut is a committed log out of the caller's device: the sessions it ended, for the
// edge cache. Valid=false: the token stood for nothing live and nothing changed.
type DeviceSignedOut struct {
	Valid bool
	SIDs  []string
}

// SignOutDevice is the public log out (accounts-flow S3): it ends only the device of the presented
// session, its chain COALESCE(parent_sid, sid) — the root session, every team session handed off from
// it, a team session opened on its own — with the chain's unused hand-off and sign-in codes and the
// Google connects in flight its sessions started (revokeChainTx; another device's connect goes on).
// Other devices of the account and credential_gen are untouched: legacy grbpwr tokens and the other
// devices keep working. Same checks as SignOutAccount, in the same transaction and lock order (the
// account first, as SignOutRoot: a hand-off or sign-in exchange either commits before and its new
// session is ended here, or starts after and finds its code spent).
func (s *Store) SignOutDevice(ctx context.Context, p AccountSignOut, now time.Time) (DeviceSignedOut, error) {
	if !signOutShapeOK(p) {
		return DeviceSignedOut{}, nil
	}
	var out DeviceSignedOut
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		out = DeviceSignedOut{}
		_, chain, ok, err := lockPresentedSessionTx(ctx, tx, p)
		if err != nil || !ok {
			return err
		}
		sids, err := revokeChainTx(ctx, tx, p.UserID, chain, now)
		if err != nil {
			return err
		}
		out = DeviceSignedOut{Valid: true, SIDs: sids}
		return nil
	})
	if err != nil {
		return DeviceSignedOut{}, err
	}
	return out, nil
}

// SignOutOtherDevices ends every session of the user outside the device chain keep, in one
// transaction: the account FOR UPDATE first (as SignOutRoot, so a hand-off or sign-in exchange,
// which holds it FOR SHARE, either commits before and its session is ended here, or starts after
// and finds its code spent), then revokeOtherDevicesTx. credential_gen does not move.
func (s *Store) SignOutOtherDevices(ctx context.Context, userID int64, keep string, l SessionLiveness, now time.Time) (DevicesSignedOut, error) {
	if userID <= 0 || strings.TrimSpace(keep) == "" {
		return DevicesSignedOut{}, errors.New("platformstore: signing out other devices needs the account and its device")
	}
	var out DevicesSignedOut
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		if _, err := lockUserByID(ctx, tx, userID); err != nil {
			if errors.Is(err, ErrUserNotFound) {
				out = DevicesSignedOut{}
				return nil
			}
			return err
		}
		var err error
		out, err = revokeOtherDevicesTx(ctx, tx, userID, keep, l, now)
		return err
	})
	if err != nil {
		return DevicesSignedOut{}, err
	}
	return out, nil
}

// revokeOtherDevicesTx revokes every unrevoked session of the user whose chain is not keep (any
// audience, expired ones too), expires the unused hand-off and sign-in codes their root sessions
// issued, and ends the Google connects in flight their sessions started (the kept device's go on).
// Devices counts the chains that had a live session (l). Inside the caller's transaction, which
// holds the account FOR UPDATE.
func revokeOtherDevicesTx(ctx context.Context, tx *sqlx.Tx, userID int64, keep string, l SessionLiveness, now time.Time) (DevicesSignedOut, error) {
	now = now.UTC()
	var rows []struct {
		SID       string    `db:"sid"`
		Chain     string    `db:"chain"`
		Aud       string    `db:"aud"`
		CreatedAt time.Time `db:"created_at"`
	}
	if err := tx.SelectContext(ctx, &rows, `SELECT sid, COALESCE(parent_sid, sid) AS chain, aud, created_at FROM user_session
WHERE user_id = ? AND revoked_at IS NULL AND COALESCE(parent_sid, sid) <> ? FOR UPDATE`, userID, keep); err != nil {
		return DevicesSignedOut{}, fmt.Errorf("platformstore: other devices: %w", err)
	}
	var out DevicesSignedOut
	liveChains := map[string]bool{}
	for _, r := range rows {
		out.SIDs = append(out.SIDs, r.SID)
		if l.live(r.Aud, r.CreatedAt) {
			liveChains[r.Chain] = true
		}
	}
	out.Devices = len(liveChains)
	if _, err := tx.ExecContext(ctx, `UPDATE user_session SET rights_revoked_at = NULL
WHERE user_id = ? AND rights_revoked_at IS NOT NULL AND COALESCE(parent_sid, sid) <> ?`, userID, keep); err != nil {
		return DevicesSignedOut{}, fmt.Errorf("platformstore: other devices: rights marks: %w", err)
	}
	if len(rows) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE user_session SET revoked_at = ?
WHERE user_id = ? AND revoked_at IS NULL AND COALESCE(parent_sid, sid) <> ?`, now, userID, keep); err != nil {
			return DevicesSignedOut{}, fmt.Errorf("platformstore: revoke other devices: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE email_token SET used_at = ?
WHERE user_id = ? AND purpose IN ('handoff', 'signin') AND used_at IS NULL AND parent_sid IS NOT NULL AND parent_sid <> ?`,
		now, userID, keep); err != nil {
		return DevicesSignedOut{}, fmt.Errorf("platformstore: other devices: codes: %w", err)
	}
	if err := expireChainLinkFlowsTx(ctx, tx, userID, keep, true, now); err != nil {
		return DevicesSignedOut{}, err
	}
	return out, nil
}

// ForgetSessionClients clears ip and user_agent of sessions dead for more than ClientRetention:
// revoked before now - ClientRetention, or never revoked and expired by then (a root session after
// rootTTL; team and console tokens live hours, so their creation counts). At most ForgetBatch rows
// per call; returns how many it cleared.
func (s *Store) ForgetSessionClients(ctx context.Context, now time.Time, rootTTL time.Duration) (int64, error) {
	cut := now.UTC().Add(-ClientRetention)
	r, err := s.db.ExecContext(ctx, `UPDATE user_session SET ip = NULL, user_agent = NULL
WHERE (ip IS NOT NULL OR user_agent IS NOT NULL)
  AND ((revoked_at IS NOT NULL AND revoked_at < ?)
    OR (revoked_at IS NULL AND ((aud = 'root' AND created_at <= ?) OR (aud <> 'root' AND created_at <= ?))))
LIMIT `+fmt.Sprint(ForgetBatch), cut, cut.Add(-rootTTL), cut)
	if err != nil {
		return 0, fmt.Errorf("platformstore: forget session clients: %w", err)
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("platformstore: forget session clients: %w", err)
	}
	return n, nil
}
