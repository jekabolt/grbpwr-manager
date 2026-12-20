package platformstore

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// The bridge from a team host to the root host (accounts-flow C1): a live team session trades
// itself for a one-time root sign-in code (IssueRootCode); ExchangeSignInCode opens a short root
// session from it. Everything the bridge gives stays in the browser and on the device it came from:
//
//   - the code is spent only with the verifier whose sha256 the page sent when it asked
//     (code_hash = that challenge; the verifier travels in a parent-domain cookie, never in the
//     address), so a code minted with someone else's team token cannot sign this browser in;
//   - the code carries the team session it was issued from as parent_sid; the exchange re-reads
//     that session (unrevoked, still a live team session) under the account lock, so a sign-out of
//     the device, a password change or a removal from the team that committed first refuses it;
//   - the root session joins the device chain, parent_sid = COALESCE(origin.parent_sid, origin.sid),
//     so the device's sign-out (SignOutRoot of the chain) revokes it with the rest;
//   - a hand-off issued by such a root ("bridged": the only root sessions with a parent_sid) keeps
//     that root as the code's parent; ExchangeHandoff re-reads it (unrevoked) and puts the team
//     session it opens in the same chain;
//   - the head of the chain (the session with sid = chain) is read live (unrevoked, FOR SHARE) on
//     every step of the bridge, and RootSessionChain, TeamSession and TeamSessionChain refuse a
//     bridged session whose head was revoked: ending the device's first session ends what the
//     bridge opened from it;
//   - every bridged session reports that head: its audience and creation time give the device's
//     own deadline, and the service never mints a token that outlives it; IssueRootCode lets the
//     service refuse a team token that would itself die before that deadline (Check), so the
//     bridge never stretches the token it was given.

// BridgeHead is the head of a device chain a bridged session was opened in.
type BridgeHead struct {
	Aud       string    `db:"aud"`
	CreatedAt time.Time `db:"created_at"`
}

type bridgeSessionRow struct {
	Aud       string         `db:"aud"`
	ParentSID sql.NullString `db:"parent_sid"`
	Chain     string         `db:"chain"`
	CreatedAt time.Time      `db:"created_at"`
}

// RootCode is what IssueRootCode needs: the live team session TeamSID of UserID in TeamID, the
// browser's Challenge (64 lowercase hex), the liveness of sessions, and Check, run on the head of the
// session's chain inside the transaction; its error refuses the code.
type RootCode struct {
	UserID    int64
	TeamID    int64
	TeamSID   string
	Challenge string
	Live      SessionLiveness
	Check     func(BridgeHead) error
}

// IssueRootCode inserts a root sign-in code (purpose signin, no enter team) for r.UserID from the
// live team session r.TeamSID of r.TeamID: the team row FOR SHARE first (lock order at DeleteTeam;
// a team that is not provisioning, active or suspended is ErrWrongTeamStatus), the account FOR
// SHARE (active, not an operator's), then the session and the membership FOR SHARE — an unrevoked
// team session of this user and team whose membership is active, else ErrTokenInvalid — and the
// head of its chain (bridgeChainTx: gone, revoked or past r.Live is ErrBridgeHead), then r.Check.
// The code's parent_sid is the team session; its code_hash is r.Challenge (a sign-in code has no
// typed code: withCode reads code_hash for verify, reset and restore only).
func (s *Store) IssueRootCode(ctx context.Context, r RootCode, t NewToken, now time.Time) error {
	t.Purpose, t.CodeHash, t.TeamID, t.ParentSID = "signin", r.Challenge, 0, r.TeamSID
	now = now.UTC()
	if t.TokenHash == "" || len(r.Challenge) != 64 || !t.ExpiresAt.After(now) || r.Check == nil {
		return errors.New("platformstore: a root code needs a live hash, the browser's challenge and a check")
	}
	if r.UserID <= 0 || r.TeamID <= 0 || r.TeamSID == "" {
		return ErrTokenInvalid
	}
	return s.inTx(ctx, func(tx *sqlx.Tx) error {
		st, err := shareTeamTx(ctx, tx, r.TeamID)
		if err != nil {
			return err
		}
		switch st {
		case "provisioning", "active", "suspended":
		default:
			return ErrWrongTeamStatus
		}
		u, err := shareUserByID(ctx, tx, r.UserID)
		if errors.Is(err, ErrUserNotFound) {
			return ErrTokenInvalid
		}
		if err != nil {
			return err
		}
		if u.Status != UserActive || u.IsOperator {
			return ErrTokenInvalid
		}
		var sids []string
		if err := tx.SelectContext(ctx, &sids, `SELECT s.sid FROM user_session s
JOIN team_member m ON m.team_id = s.team_id AND m.user_id = s.user_id
WHERE s.sid = ? AND s.user_id = ? AND s.team_id = ? AND s.aud = 'team' AND s.revoked_at IS NULL AND m.status = 'active'
FOR SHARE OF s, m`, r.TeamSID, r.UserID, r.TeamID); err != nil {
			return fmt.Errorf("platformstore: root code session: %w", err)
		}
		if len(sids) == 0 {
			return ErrTokenInvalid
		}
		_, head, ok, err := bridgeChainTx(ctx, tx, r.TeamSID, r.UserID, r.Live)
		if err != nil {
			return err
		}
		if !ok {
			return ErrBridgeHead
		}
		if err := r.Check(head); err != nil {
			return err
		}
		return insertTokenTx(ctx, tx, r.UserID, t, now)
	})
}

// ErrBridgeHead: the session is live but the head of its device chain is not (revoked, pruned or past
// its lifetime), so it has no device to lend; the root's own sign-in still works.
var ErrBridgeHead = errors.New("platformstore: the device's first session ended")

// ValidChallenge: 64 lowercase hex, a sha256 written the way VerifierMatches compares it.
func ValidChallenge(v string) bool {
	if len(v) != 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidVerifier: 43–128 characters of A–Z a–z 0–9 - . _ ~ (a PKCE code_verifier); the page's is 32
// random bytes in base64url, 43 characters.
func ValidVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	return true
}

// VerifierMatches reports, in constant time, whether challenge (hex sha256, as stored in code_hash)
// is the hash of verifier. A malformed verifier or challenge (an empty one too) never matches.
func VerifierMatches(challenge, verifier string) bool {
	if !ValidVerifier(verifier) || !ValidChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// bridgeChainTx reads, FOR SHARE, the user's unrevoked session sid and the unrevoked head of its
// chain; ok=false when the session is gone or revoked, the head row is gone (the oldest rows are
// pruned past MaxSessionsPerUser) or revoked, or either is past l.
func bridgeChainTx(ctx context.Context, tx *sqlx.Tx, sid string, userID int64, l SessionLiveness) (bridgeSessionRow, BridgeHead, bool, error) {
	var rows []bridgeSessionRow
	if err := tx.SelectContext(ctx, &rows, `SELECT aud, parent_sid, COALESCE(parent_sid, sid) AS chain, created_at
FROM user_session WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`, sid, userID); err != nil {
		return bridgeSessionRow{}, BridgeHead{}, false, fmt.Errorf("platformstore: bridge session: %w", err)
	}
	if len(rows) == 0 || !l.live(rows[0].Aud, rows[0].CreatedAt) {
		return bridgeSessionRow{}, BridgeHead{}, false, nil
	}
	o := rows[0]
	var heads []BridgeHead
	if err := tx.SelectContext(ctx, &heads, `SELECT aud, created_at FROM user_session WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`,
		o.Chain, userID); err != nil {
		return bridgeSessionRow{}, BridgeHead{}, false, fmt.Errorf("platformstore: bridge chain head: %w", err)
	}
	if len(heads) == 0 || !l.live(heads[0].Aud, heads[0].CreatedAt) {
		return bridgeSessionRow{}, BridgeHead{}, false, nil
	}
	return o, heads[0], true, nil
}

// bridgedHeadTx, inside a transaction that already holds the root session rootSID (CreateTeam,
// AcceptMyInvite), locks the head of its device chain FOR SHARE when the root is bridged (it has a
// parent_sid): a sign-out or a password change of the team session the bridge opened from either
// commits first and refuses the call (ErrTokenInvalid) or waits for it. The head's age was checked
// with the token (RootSessionChain); a root of its own (no parent) passes.
func bridgedHeadTx(ctx context.Context, tx *sqlx.Tx, rootSID string, userID int64) error {
	var parents []sql.NullString
	if err := tx.SelectContext(ctx, &parents, `SELECT parent_sid FROM user_session WHERE sid = ? AND user_id = ?`,
		rootSID, userID); err != nil {
		return fmt.Errorf("platformstore: root chain: %w", err)
	}
	if len(parents) != 1 {
		return ErrTokenInvalid
	}
	if !parents[0].Valid {
		return nil
	}
	var heads []string
	if err := tx.SelectContext(ctx, &heads, `SELECT sid FROM user_session
WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`, parents[0].String, userID); err != nil {
		return fmt.Errorf("platformstore: root chain head: %w", err)
	}
	if len(heads) != 1 {
		return ErrTokenInvalid
	}
	return nil
}
