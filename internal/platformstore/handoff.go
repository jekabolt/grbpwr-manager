package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
)

// Session audiences (user_session.aud).
const (
	SessionTeam    = "team"
	SessionConsole = "console"
	SessionRoot    = "root"
	// MaxSessionsPerUser bounds both live and revoked session rows. Opening another session keeps
	// that new row and evicts the oldest others, each with every row opened under it (capSessionsTx),
	// so successful-sign-in traffic cannot grow the table.
	MaxSessionsPerUser = 100
)

// MemberTeam is one team a user is an active member of, as the root host lists it after sign-in.
type MemberTeam struct {
	TeamID int64  `db:"team_id"`
	Slug   string `db:"slug"`
	Name   string `db:"name"`
	Role   string `db:"role"`
	Status string `db:"status"`
	// LogoSHA is the sha256 of the team's logo, "" when it has none.
	LogoSHA string `db:"logo_sha"`
}

// CreateSession inserts a user_session row. teamID 0 = none (root, console). credGen is the
// account's credential_gen as the caller read it with the password it checked: the row is
// inserted only while it is unchanged, so a sign-in that checked the old password cannot open a
// session after a password change committed (ErrCredentialsChanged).
func (s *Store) CreateSession(ctx context.Context, sid string, userID, teamID int64, aud string, credGen int64, now time.Time) error {
	return s.inTx(ctx, func(tx *sqlx.Tx) error {
		return createSession(ctx, tx, sid, userID, teamID, aud, credGen, now)
	})
}

func createSession(ctx context.Context, e sqlx.ExtContext, sid string, userID, teamID int64, aud string, credGen int64, now time.Time) error {
	return createSessionTx(ctx, e, sid, userID, teamID, aud, "", credGen, now)
}

// createSessionTx is createSession with the root session the new one was opened from (parentSID,
// "" = none): a root sign-out revokes every session that names it. The device the request came
// from (WithSessionClient on ctx) is recorded with it.
func createSessionTx(ctx context.Context, e sqlx.ExtContext, sid string, userID, teamID int64, aud, parentSID string,
	credGen int64, now time.Time) error {
	var team, parent any
	if teamID > 0 {
		team = teamID
	}
	if parentSID != "" {
		parent = parentSID
	}
	if err := lockSessionOwnerTx(ctx, e, userID); err != nil {
		return err
	}
	ua, ip := sessionClientArgs(ctx)
	// A console session needs an operator whose password no team owner set (the mark: an owner who
	// knows the password must never reach the console), whatever path opens it.
	console := ""
	if aud == SessionConsole {
		console = ` AND is_operator = 1 AND password_set_team IS NULL`
	}
	r, err := e.ExecContext(ctx, `INSERT INTO user_session (sid, user_id, team_id, aud, created_at, last_seen_at, parent_sid, user_agent, ip, cred_gen)
SELECT ?, id, ?, ?, ?, ?, ?, ?, ?, credential_gen FROM platform_user WHERE id = ? AND credential_gen = ?`+console,
		sid, team, aud, now, now, parent, ua, ip, userID, credGen)
	if err != nil {
		return fmt.Errorf("platformstore: create session: %w", err)
	}
	if n, err := r.RowsAffected(); err != nil {
		return fmt.Errorf("platformstore: create session: %w", err)
	} else if n == 0 {
		return ErrCredentialsChanged
	}
	return capSessionsTx(ctx, e, userID, sid, now)
}

// lockSessionOwnerTx takes the account row FOR UPDATE. Every transaction that opens a session holds
// it before the insert, and the insert is where the cap evicts (capSessionsTx), so opening and
// evicting sessions of one person run one at a time: a child opened under a head and the eviction
// of that head never interleave. Callers that read the account first take it FOR UPDATE already
// (lockUserByID), never FOR SHARE, so two openers never both hold a shared lock and upgrade.
func lockSessionOwnerTx(ctx context.Context, e sqlx.ExtContext, userID int64) error {
	var ids []int64
	if err := sqlx.SelectContext(ctx, e, &ids, `SELECT id FROM platform_user WHERE id = ? FOR UPDATE`, userID); err != nil {
		return fmt.Errorf("platformstore: lock session owner: %w", err)
	}
	return nil
}

type cappedSession struct {
	SID       string         `db:"sid"`
	ParentSID sql.NullString `db:"parent_sid"`
	Revoked   bool           `db:"revoked"`
}

// capSessionsTx keeps the user's session rows at MaxSessionsPerUser after sid was inserted. It never
// removes a parent alone: it evicts the oldest row together with every row opened under it (a
// device chain, or the bridge's branch of one), so no session outlives the row it hangs on — a
// session whose parent row is gone is refused (bridgeHeadLive, RootSessionChain). Branches that are
// revoked through go first, then the oldest live ones; sid and the rows it was opened under are
// never evicted. The unused hand-off and sign-in codes issued from an evicted row are spent with it,
// in the same transaction, so no code opens a session under a row that is gone. The rows are read
// FOR UPDATE (the latest committed state, under the account lock of lockSessionOwnerTx).
func capSessionsTx(ctx context.Context, e sqlx.ExtContext, userID int64, sid string, now time.Time) error {
	var rows []cappedSession
	if err := sqlx.SelectContext(ctx, e, &rows, `SELECT sid, parent_sid, revoked_at IS NOT NULL AS revoked
FROM user_session WHERE user_id = ? ORDER BY created_at, sid FOR UPDATE`, userID); err != nil {
		return fmt.Errorf("platformstore: cap user sessions: %w", err)
	}
	drop := sessionsPastCap(rows, sid, MaxSessionsPerUser)
	for len(drop) > 0 {
		n := min(len(drop), 500)
		q, args, err := sqlx.In(`DELETE FROM user_session WHERE user_id = ? AND sid IN (?)`, userID, drop[:n])
		if err != nil {
			return fmt.Errorf("platformstore: cap user sessions: %w", err)
		}
		if _, err := e.ExecContext(ctx, e.Rebind(q), args...); err != nil {
			return fmt.Errorf("platformstore: cap user sessions: %w", err)
		}
		q, args, err = sqlx.In(`UPDATE email_token SET used_at = ?
WHERE user_id = ? AND purpose IN ('handoff', 'signin') AND used_at IS NULL AND parent_sid IN (?)`, now, userID, drop[:n])
		if err != nil {
			return fmt.Errorf("platformstore: cap user sessions: codes: %w", err)
		}
		if _, err := e.ExecContext(ctx, e.Rebind(q), args...); err != nil {
			return fmt.Errorf("platformstore: cap user sessions: codes: %w", err)
		}
		drop = drop[n:]
	}
	return nil
}

// sessionsPastCap picks the rows to evict from rows (oldest first) so at most limit stay: whole
// branches (a row and everything under it), the ones revoked through first, never keep or the
// rows it hangs on.
func sessionsPastCap(rows []cappedSession, keep string, limit int) []string {
	if len(rows) <= limit {
		return nil
	}
	parent := make(map[string]string, len(rows))
	children := map[string][]string{}
	revoked := make(map[string]bool, len(rows))
	for _, r := range rows {
		revoked[r.SID] = r.Revoked
		if r.ParentSID.Valid && r.ParentSID.String != r.SID {
			parent[r.SID] = r.ParentSID.String
			children[r.ParentSID.String] = append(children[r.ParentSID.String], r.SID)
		}
	}
	kept := map[string]bool{}
	for p := keep; p != "" && !kept[p]; p = parent[p] {
		kept[p] = true
	}
	branch := func(top string) []string {
		var out []string
		seen := map[string]bool{}
		for stack := []string{top}; len(stack) > 0; {
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[x] {
				continue
			}
			seen[x] = true
			out = append(out, x)
			stack = append(stack, children[x]...)
		}
		return out
	}
	gone := map[string]bool{}
	var drop []string
	left := len(rows)
	for _, deadOnly := range []bool{true, false} {
		for _, r := range rows {
			if left <= limit {
				return drop
			}
			if kept[r.SID] || gone[r.SID] {
				continue
			}
			b := branch(r.SID)
			if deadOnly && slices.ContainsFunc(b, func(x string) bool { return !revoked[x] }) {
				continue
			}
			for _, x := range b {
				if !gone[x] {
					gone[x] = true
					drop = append(drop, x)
					left--
				}
			}
		}
	}
	return drop
}

// RevokeSession revokes one session (sign-out). An unknown or revoked sid is not an error.
func (s *Store) RevokeSession(ctx context.Context, sid string, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE user_session SET revoked_at = ? WHERE sid = ? AND revoked_at IS NULL`, now, sid); err != nil {
		return fmt.Errorf("platformstore: revoke session: %w", err)
	}
	return nil
}

// MemberTeams lists the user's active memberships in teams that are past sign-up and not deleted,
// a team waiting for approval (review) included — the root list shows it marked.
func (s *Store) MemberTeams(ctx context.Context, userID int64) ([]MemberTeam, error) {
	var out []MemberTeam
	if err := s.db.SelectContext(ctx, &out, `SELECT m.team_id, t.slug, t.name, m.role, t.status, COALESCE(l.sha256, '') AS logo_sha
FROM team_member m JOIN team t ON t.id = m.team_id LEFT JOIN team_logo l ON l.team_id = t.id
WHERE m.user_id = ? AND m.status = 'active' AND t.status IN ('review', 'provisioning', 'active', 'suspended')
ORDER BY t.name, t.id`, userID); err != nil {
		return nil, fmt.Errorf("platformstore: member teams: %w", err)
	}
	return out, nil
}

// Membership returns the user's active membership in a team that is past sign-up and not deleted
// (status read fresh, not from the directory cache). ok=false when there is none — also for a team
// in review, which has no workspace yet and is never entered.
func (s *Store) Membership(ctx context.Context, userID, teamID int64) (MemberTeam, bool, error) {
	var m MemberTeam
	err := s.db.GetContext(ctx, &m, `SELECT m.team_id, t.slug, t.name, m.role, t.status, COALESCE(l.sha256, '') AS logo_sha
FROM team_member m JOIN team t ON t.id = m.team_id LEFT JOIN team_logo l ON l.team_id = t.id
WHERE m.user_id = ? AND m.team_id = ? AND m.status = 'active' AND t.status IN ('provisioning', 'active', 'suspended')`,
		userID, teamID)
	if isNoRows(err) {
		return MemberTeam{}, false, nil
	}
	if err != nil {
		return MemberTeam{}, false, fmt.Errorf("platformstore: membership: %w", err)
	}
	return m, true, nil
}

// IssueOperatorEntry binds a one-use launch to its live console session.
func (s *Store) IssueOperatorEntry(ctx context.Context, userID int64, consoleSID string, t NewToken, now time.Time) error {
	t.Purpose = "handoff"
	if !ValidChallenge(t.CodeHash) {
		return errors.New("platformstore: an operator entry needs the browser's challenge (64 hex)")
	}
	if t.TeamID <= 0 {
		return errors.New("platformstore: an operator entry needs a team")
	}
	return s.inTx(ctx, func(tx *sqlx.Tx) error {
		st, err := shareTeamTx(ctx, tx, t.TeamID)
		if err != nil {
			return err
		}
		switch st {
		case "provisioning", "active", "suspended":
		default:
			return ErrWrongTeamStatus
		}
		var auds []string
		if err := tx.SelectContext(ctx, &auds, `SELECT aud FROM user_session
WHERE sid = ? AND user_id = ? AND revoked_at IS NULL FOR SHARE`, consoleSID, userID); err != nil {
			return fmt.Errorf("platformstore: hand-off session: %w", err)
		}
		if len(auds) != 1 || auds[0] != SessionConsole {
			return ErrTokenInvalid
		}
		t.ParentSID = consoleSID
		return insertTokenTx(ctx, tx, userID, t, now)
	})
}
