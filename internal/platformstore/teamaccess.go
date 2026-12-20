package platformstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// TeamSession reads the live tuple behind a team token in one query: the session sid belongs to
// user uid in team tid with aud team and is not revoked, the platform user is active, and the
// membership (tid, uid) is active. A session opened through the bridge (its parent, the head of
// the device chain, is a team session) also needs that head unrevoked (bridgeHeadLive). ok=false
// when any part is missing; role is the membership role.
func (s *Store) TeamSession(ctx context.Context, sid string, uid, tid int64) (string, bool, error) {
	if sid == "" || uid <= 0 || tid <= 0 {
		return "", false, nil
	}
	var roles []string
	err := s.db.SelectContext(ctx, &roles, `
SELECT m.role
FROM user_session s
JOIN platform_user u ON u.id = s.user_id
JOIN team_member m ON m.team_id = s.team_id AND m.user_id = s.user_id
`+bridgeHeadJoin+`
WHERE s.sid = ? AND s.user_id = ? AND s.team_id = ? AND s.aud = 'team' AND s.revoked_at IS NULL
  AND u.status = 'active' AND m.status = 'active' AND `+bridgeHeadLive, sid, uid, tid)
	if err != nil {
		return "", false, fmt.Errorf("platformstore: team session: %w", err)
	}
	if len(roles) == 0 {
		return "", false, nil
	}
	return roles[0], true, nil
}

// bridgeHeadJoin and bridgeHeadLive refuse a team session s whose parent h is gone or is a revoked
// team session: only the bridge opens a team session under a team session (the chain's head; a
// hand-off from a root keeps the root as parent, and the root's sign-out revokes it itself). No row
// is removed while rows hang on it (the session cap evicts whole branches, capSessionsTx; a team or
// an account is deleted with all its sessions), so a missing parent means the chain is gone.
const (
	bridgeHeadJoin = `LEFT JOIN user_session h ON h.sid = s.parent_sid AND h.user_id = s.user_id`
	bridgeHeadLive = `(s.parent_sid IS NULL OR (h.sid IS NOT NULL AND (h.aud <> 'team' OR h.revoked_at IS NULL)))`
)

// RevokeTeamSessions revokes every live team session of user uid in team tid and returns their
// sids, so the caller can drop them from the edge cache (tenantbind.Binder.InvalidateSession).
// Member removal and demotion call it right after the membership change (not built in this lane).
func (s *Store) RevokeTeamSessions(ctx context.Context, uid, tid int64, now time.Time) ([]string, error) {
	var sids []string
	if err := s.db.SelectContext(ctx, &sids,
		`SELECT sid FROM user_session WHERE user_id = ? AND team_id = ? AND revoked_at IS NULL`, uid, tid); err != nil {
		return nil, fmt.Errorf("platformstore: list team sessions: %w", err)
	}
	if len(sids) == 0 {
		return nil, nil
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE user_session SET revoked_at = ? WHERE user_id = ? AND team_id = ? AND revoked_at IS NULL`,
		now.UTC(), uid, tid); err != nil {
		return nil, fmt.Errorf("platformstore: revoke team sessions: %w", err)
	}
	return sids, nil
}

// ErrCredentialsChanged: the account's credential generation moved (a password change committed)
// between reading the account and writing what the old password was supposed to buy.
var ErrCredentialsChanged = errors.New("platformstore: credentials changed")

// CredentialChange is a committed password change: the account's new credential generation (legacy
// team #1 tokens carry it) and the sessions it revoked, which the caller drops from its cache.
type CredentialChange struct {
	Gen  int64
	SIDs []string
}

// teamOneUser is the platform user behind a team #1 admin.
type teamOneUser struct {
	ID     int64  `db:"id"`
	Hash   string `db:"password_hash"`
	Gen    int64  `db:"credential_gen"`
	Status string `db:"status"`
	// Member is the team #1 membership's status: only 'active' signs in.
	Member string `db:"member_status"`
	// Role is the team #1 membership's role.
	Role string `db:"member_role"`
}

// teamOneUserSQL finds the platform user of a team #1 admin by handle THROUGH team #1 membership
// (any membership status): a platform user who only shares the handle is never touched.
const teamOneUserSQL = `SELECT u.id, u.password_hash, u.credential_gen, u.status, m.status AS member_status, m.role AS member_role
FROM platform_user u JOIN team_member m ON m.user_id = u.id AND m.team_id = 1
WHERE u.handle = ?`

// LegacyGenGone is the credential generation LegacyCredGen answers for a handle with no live team
// #1 membership behind it (no platform user in team #1, the membership removed, left, frozen or
// still joining, the account not active): no token carries it, so every legacy token of the
// handle is refused, and the edge caches the answer like any generation.
const LegacyGenGone int64 = math.MaxInt64

// changeCredentialsTx is the one credential write: the hash (when given; password_changed_at is now
// for a usable one, NULL for an unusable one), credential_gen + 1, every live session revoked, every
// unused hand-off, provider sign-in code and verify letter expired (a verify letter signs in: one
// held from before the change must not open a session on the new generation; a pending team still
// waiting gets a fresh letter by ResendVerification), with a hash every unused reset letter too, and
// every Google connect in flight ended.
// Inside the caller's transaction.
func changeCredentialsTx(ctx context.Context, tx *sqlx.Tx, userID int64, hash string, now time.Time) (CredentialChange, error) {
	now = now.UTC()
	if hash != "" {
		var changed any = now
		if IsUnusableHash(hash) {
			changed = nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET password_hash = ?, credential_gen = credential_gen + 1,
password_changed_at = ? WHERE id = ?`, hash, changed, userID); err != nil {
			return CredentialChange{}, fmt.Errorf("platformstore: set password: %w", err)
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET credential_gen = credential_gen + 1 WHERE id = ?`, userID); err != nil {
		return CredentialChange{}, fmt.Errorf("platformstore: bump credentials: %w", err)
	}
	if err := expireLinkFlowsTx(ctx, tx, userID, now); err != nil {
		return CredentialChange{}, err
	}
	var c CredentialChange
	if err := tx.GetContext(ctx, &c.Gen, `SELECT credential_gen FROM platform_user WHERE id = ?`, userID); err != nil {
		return CredentialChange{}, fmt.Errorf("platformstore: read credential generation: %w", err)
	}
	if err := tx.SelectContext(ctx, &c.SIDs,
		`SELECT sid FROM user_session WHERE user_id = ? AND revoked_at IS NULL FOR UPDATE`, userID); err != nil {
		return CredentialChange{}, fmt.Errorf("platformstore: live sessions: %w", err)
	}
	// A session a rights change ended can no longer be swapped for a new one (RefreshTeamSession).
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_session SET rights_revoked_at = NULL WHERE user_id = ? AND rights_revoked_at IS NOT NULL`, userID); err != nil {
		return CredentialChange{}, fmt.Errorf("platformstore: clear rights marks: %w", err)
	}
	if len(c.SIDs) > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE user_session SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, now, userID); err != nil {
			return CredentialChange{}, fmt.Errorf("platformstore: revoke sessions: %w", err)
		}
	}
	// A written password also expires every unused reset letter (link and code): one sent before the
	// change must not change the password again. A bump with no new hash (sign-out everywhere) keeps
	// them: the letter in the account's own inbox is the way back from a stolen session.
	purposes := `'handoff', 'signin', 'verify', 'verify_join'`
	if hash != "" {
		purposes += `, 'reset'`
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE email_token SET used_at = ? WHERE user_id = ? AND purpose IN (`+purposes+`) AND used_at IS NULL`, now, userID); err != nil {
		return CredentialChange{}, fmt.Errorf("platformstore: expire hand-offs, sign-in codes, verify and reset letters: %w", err)
	}
	return c, nil
}

// keptChainChange is a committed changeCredentialsKeepChainTx: the generation, the ended sessions
// and how many live devices they were.
type keptChainChange struct {
	Gen     int64
	SIDs    []string
	Devices int
}

// changeCredentialsKeepChainTx is changeCredentialsTx for a person changing their own password (P0
// §3.4): the new hash with password_changed_at now and credential_gen + 1 (legacy team #1 tokens of
// the old generation die, a sign-in that checked the old password opens no session), every unused
// hand-off, sign-in code, verify and reset letter expired, every Google connect in flight ended.
// Sessions: signOutOthers ends every one outside keepChain (revokeOtherDevicesTx); false ends none.
// The caller's own sid token lives on (gen is checked for legacy tokens only). Inside the caller's
// transaction, which holds the account FOR UPDATE.
func changeCredentialsKeepChainTx(ctx context.Context, tx *sqlx.Tx, userID int64, hash, keepChain string, signOutOthers bool,
	live SessionLiveness, now time.Time) (keptChainChange, error) {
	now = now.UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET password_hash = ?, credential_gen = credential_gen + 1,
password_changed_at = ? WHERE id = ?`, hash, now, userID); err != nil {
		return keptChainChange{}, fmt.Errorf("platformstore: change password: %w", err)
	}
	// Other devices may stay signed in, but no session a rights change ended can be swapped any more.
	if _, err := tx.ExecContext(ctx,
		`UPDATE user_session SET rights_revoked_at = NULL WHERE user_id = ? AND rights_revoked_at IS NOT NULL`, userID); err != nil {
		return keptChainChange{}, fmt.Errorf("platformstore: clear rights marks: %w", err)
	}
	var c keptChainChange
	if err := tx.GetContext(ctx, &c.Gen, `SELECT credential_gen FROM platform_user WHERE id = ?`, userID); err != nil {
		return keptChainChange{}, fmt.Errorf("platformstore: read credential generation: %w", err)
	}
	if signOutOthers {
		d, err := revokeOtherDevicesTx(ctx, tx, userID, keepChain, live, now)
		if err != nil {
			return keptChainChange{}, err
		}
		c.SIDs, c.Devices = d.SIDs, d.Devices
	}
	// The sessions this change leaves alive carry the new generation (a later rights change may swap
	// them, RefreshTeamSession); every ended one keeps the old and can never be swapped.
	if _, err := tx.ExecContext(ctx, `UPDATE user_session SET cred_gen = ? WHERE user_id = ? AND revoked_at IS NULL`,
		c.Gen, userID); err != nil {
		return keptChainChange{}, fmt.Errorf("platformstore: change password: session generation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE email_token SET used_at = ?
WHERE user_id = ? AND purpose IN ('handoff', 'signin', 'verify', 'verify_join', 'reset') AND used_at IS NULL`, now, userID); err != nil {
		return keptChainChange{}, fmt.Errorf("platformstore: expire codes and letters: %w", err)
	}
	if err := expireLinkFlowsTx(ctx, tx, userID, now); err != nil {
		return keptChainChange{}, err
	}
	return c, nil
}

// TeamOneProof is what the current-password field of the old team #1 change proved, judged on the
// locked account's own hash (TeamOneChange.Prove).
type TeamOneProof int

const (
	// TeamOneProofNone: neither the account's password nor the master password — refused.
	TeamOneProofNone TeamOneProof = iota
	// TeamOneProofOwn: the account's current password. A value that is the master password too
	// counts here: it is the person's own.
	TeamOneProofOwn
	// TeamOneProofMaster: only the master password. Someone else's hand: the guarded set.
	TeamOneProofMaster
)

// TeamOneChange is the old team #1 password change (AuthService.ChangePassword in teams mode).
type TeamOneChange struct {
	Handle, Hash string
	// Prove judges the request's current password against the locked account's stored hash, the
	// account's own first. Required.
	Prove func(stored string) TeamOneProof
	// Master is the master branch's door: the request's IP, the audit's «via», the letter's base
	// domain. Its ActorHandle is ignored: the caller is signed in as no one. Its IP also goes on the
	// own branch's lift row.
	Master TeamOneSet
	Now    time.Time
}

// TeamOneChanged is what the old team #1 change did.
type TeamOneChanged struct {
	CredentialChange
	// Master: only the master password proved it, and it went as someone else's set
	// (teamOneSetTx → setOthersPasswordTx): another team or an operator refused, the hourly cap,
	// the mark of team #1, every session revoked, the letter, the audit naming no actor.
	Master bool
	// Unmarked: the account's own change lifted a team owner's mark from an account with no email
	// (liftOwnMarkTx, audited as password_change with mark_lifted).
	Unmarked bool
}

// SetPasswordAndRevokeSessions is the authoritative password write of the old team #1 change in
// teams mode, in ONE transaction, locked as ResetTeamOneByAdmin locks (team #1 FOR SHARE, the
// membership, the account): Prove judges the current password against the account's own hash (the
// tenant admins hash is only a mirror and may lag), then
//   - the account's own password: changeCredentialsTx (every session revoked), and an account with
//     no email lifts a team owner's mark as the profile change does (liftOwnMarkTx);
//   - only the master password: the guarded set of someone else's password (teamOneSetTx with no
//     actor): ErrMemberElsewhere for an account in another team or an operator, ErrMemberPasswordCap
//     over the hourly cap, else the mark, the revocation, the letter and the audit (via Master.Via).
//
// ErrUserNotFound when no team #1 member has the handle (a platform user who only shares it is
// never touched); ErrPasswordMismatch when neither proves it, and nothing changes.
func (s *Store) SetPasswordAndRevokeSessions(ctx context.Context, p TeamOneChange) (TeamOneChanged, error) {
	if strings.TrimSpace(p.Hash) == "" {
		return TeamOneChanged{}, fmt.Errorf("platformstore: empty password hash")
	}
	if p.Prove == nil {
		return TeamOneChanged{}, errors.New("platformstore: a password change without the current password")
	}
	var out TeamOneChanged
	err := s.inTxFreshRetry(ctx, func(tx *sqlx.Tx) error {
		out = TeamOneChanged{}
		team, err := shareTeamOneTx(ctx, tx)
		if err != nil {
			return err
		}
		u, err := lockTeamOneMemberTx(ctx, tx, p.Handle)
		if err != nil {
			return err
		}
		switch p.Prove(u.PasswordHash) {
		case TeamOneProofOwn:
			c, err := changeCredentialsTx(ctx, tx, u.ID, p.Hash, p.Now)
			if err != nil {
				return err
			}
			out.CredentialChange = c
			if out.Unmarked, err = liftOwnMarkTx(ctx, tx, u, true); err != nil {
				return err
			}
			if out.Unmarked {
				return memberPasswordAuditTx(ctx, tx, passwordAction{TeamID: tenant.TeamOneID, ActorID: u.ID, IP: p.Master.IP,
					Via: viaTeamOneChange, Now: p.Now}, auditPasswordChange, u, map[string]string{"mark_lifted": "true"})
			}
			return nil
		case TeamOneProofMaster:
			by := p.Master
			by.ActorHandle = ""
			c, err := teamOneSetTx(ctx, tx, u, team, by, p.Hash, p.Now)
			if err != nil {
				return err
			}
			out.CredentialChange, out.Master = c, true
			return nil
		default:
			return ErrPasswordMismatch
		}
	})
	if err != nil {
		return TeamOneChanged{}, err
	}
	return out, nil
}

const (
	// viaTeamOneChange is the audit's «via» of the old team #1 change made with the account's own password.
	viaTeamOneChange = "team_one_change"
	// auditPasswordChange is the action of an own password change (the profile writes the same).
	auditPasswordChange = "password_change"
)

// lockTeamOneMemberTx locks the team #1 account under handle as the guarded writes do, after team
// #1 FOR SHARE: the id read plainly through team #1 membership, then the account and the membership
// row FOR UPDATE (team → account → membership, the joins' order), and the handle re-checked.
// ErrUserNotFound when there is none, ErrNotMember when the membership is not active. The plain
// first read comes before the lock, so its callers run in inTxFresh: the pair cap counts after it.
func lockTeamOneMemberTx(ctx context.Context, tx *sqlx.Tx, handle string) (User, error) {
	var ids []int64
	if err := tx.SelectContext(ctx, &ids, `SELECT m.user_id FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = 1 AND u.handle = ?`, handle); err != nil {
		return User{}, fmt.Errorf("platformstore: find team #1 user: %w", err)
	}
	if len(ids) == 0 {
		return User{}, ErrUserNotFound
	}
	u, err := lockUserByID(ctx, tx, ids[0])
	if err != nil {
		return User{}, err
	}
	var st []string
	if err := tx.SelectContext(ctx, &st, `SELECT status FROM team_member WHERE team_id = 1 AND user_id = ? FOR UPDATE`, ids[0]); err != nil {
		return User{}, fmt.Errorf("platformstore: lock team #1 member: %w", err)
	}
	if len(st) == 0 {
		return User{}, ErrUserNotFound
	}
	// A removed, departed, frozen or joining person is not let back in through an old door: their
	// password is theirs, in every other team, and only a new invite returns them here.
	if st[0] != "active" {
		return User{}, ErrNotMember
	}
	if u.Handle != handle {
		return User{}, ErrUserNotFound
	}
	return u, nil
}

// TeamOneSet is who sets a team #1 account's password through an old door of the admin panel, and
// from where: the acting admin's handle ("" = the master-password bootstrap, no person), the
// request's IP, the door (the audit's «via»), and the base domain the letter's sign-in link uses.
type TeamOneSet struct {
	ActorHandle string
	IP, Via     string
	Base        string
}

// teamOneSetTx is the old doors' way into setOthersPasswordTx for the team #1 account u (locked
// FOR UPDATE, after team #1 FOR SHARE). The actor is resolved through team #1 membership (unknown
// or none = no person: the audit and the mark name nobody, the letter names the team). The actor
// setting their own account's password is their own change: the one credential write, no mark.
func teamOneSetTx(ctx context.Context, tx *sqlx.Tx, u User, team TeamBrief, by TeamOneSet, hash string, now time.Time) (CredentialChange, error) {
	a := passwordAction{TeamID: tenant.TeamOneID, IP: by.IP, Via: by.Via, Now: now, Hash: hash}
	if h := strings.TrimSpace(by.ActorHandle); h != "" {
		var rows []struct {
			ID     int64  `db:"id"`
			First  string `db:"first_name"`
			Last   string `db:"last_name"`
			Public string `db:"public_username"`
		}
		if err := tx.SelectContext(ctx, &rows, `SELECT u.id, COALESCE(u.first_name, '') AS first_name,
COALESCE(u.last_name, '') AS last_name, COALESCE(u.public_username, '') AS public_username
FROM platform_user u JOIN team_member m ON m.user_id = u.id AND m.team_id = 1 WHERE u.handle = ?`, h); err != nil {
			return CredentialChange{}, fmt.Errorf("platformstore: team #1 actor: %w", err)
		}
		a.From = h
		if len(rows) > 0 {
			a.ActorID = rows[0].ID
			if name := DisplayName(rows[0].First, rows[0].Last); name != "" {
				a.From = name
			} else if rows[0].Public != "" {
				a.From = rows[0].Public
			}
		}
	}
	if a.ActorID == u.ID {
		return changeCredentialsTx(ctx, tx, u.ID, hash, now)
	}
	if base := strings.ToLower(strings.TrimSpace(by.Base)); base != "" && team.Slug != "" {
		a.Link = platformurl.Workspace(base, team.Slug, "/", nil, "")
	}
	c, _, err := setOthersPasswordTx(ctx, tx, u, team, a)
	return c, err
}

// shareTeamOneTx takes team #1 FOR SHARE (the first lock, as every membership change) and reads
// it. A missing team #1 has no members: ErrUserNotFound.
func shareTeamOneTx(ctx context.Context, tx *sqlx.Tx) (TeamBrief, error) {
	var rows []TeamBrief
	if err := tx.SelectContext(ctx, &rows, `SELECT id, slug, name, status FROM team WHERE id = 1 FOR SHARE`); err != nil {
		return TeamBrief{}, fmt.Errorf("platformstore: share team #1: %w", err)
	}
	if len(rows) == 0 {
		return TeamBrief{}, ErrUserNotFound
	}
	return rows[0], nil
}

// ResetTeamOneByAdmin is an admin of the panel setting another team #1 account's password
// (AdminService.ResetAccountPassword in teams mode; the caller checked the accounts permission), in
// one transaction: guardAccountTx first (team #1 FOR UPDATE — the lock every people change and
// SetTeamCreator take —, the actor, the membership, the creator guard: the team's creator is refused
// to anyone but themself and an operator), then team #1 read, the membership row and the account
// FOR UPDATE, and setOthersPasswordTx through teamOneSetTx — the same rules as an owner's set on the
// people screen (other teams and operators refused, the team's hourly cap, the mark, the letter, the
// audit). ErrUserNotFound when no team #1 member has the handle; ErrNotMember when that membership
// is not active; the guard's errors (ErrNotOwner, ErrCreatorTarget, ErrNoCreator) unwrapped.
func (s *Store) ResetTeamOneByAdmin(ctx context.Context, g AccountGuard, hash string, by TeamOneSet, now time.Time) (CredentialChange, error) {
	if strings.TrimSpace(hash) == "" || IsUnusableHash(hash) {
		return CredentialChange{}, fmt.Errorf("platformstore: reset without a usable hash")
	}
	g.TeamID, g.LetsIn = tenant.TeamOneID, true
	g.Handle = strings.TrimSpace(g.Handle)
	var c CredentialChange
	err := s.inTxFreshRetry(ctx, func(tx *sqlx.Tx) error {
		c = CredentialChange{}
		if _, err := guardAccountTx(ctx, tx, g); err != nil {
			return err
		}
		team, err := shareTeamOneTx(ctx, tx)
		if err != nil {
			return err
		}
		// Lock order team, account, member row (the joins' and SetMemberPassword's).
		u, err := lockTeamOneMemberTx(ctx, tx, g.Handle)
		if err != nil {
			return err
		}
		c, err = teamOneSetTx(ctx, tx, u, team, by, hash, now)
		return err
	})
	if err != nil {
		return CredentialChange{}, err
	}
	return c, nil
}

// TeamOneCred is the control-plane side of a team #1 admin's credentials.
type TeamOneCred struct {
	Hash     string
	Gen      int64
	Disabled bool
	// Owner: the team #1 role is owner. Only an owner's legacy token is minted super: the tenant
	// admins row's flag is a mirror and can lag a demotion.
	Owner bool
}

// TeamOneCredentials reads the control-plane hash, credential generation and status of the team #1
// admin with this handle: the old /api/auth/login checks the password against it (the tenant
// admins row is only a mirror). linked=false: no team #1 membership of any status has the handle.
// Disabled: the account is disabled or deleted, or the membership is not active — a removed or
// departed person comes back only through a new invite, never through the old login.
func (s *Store) TeamOneCredentials(ctx context.Context, handle string) (TeamOneCred, bool, error) {
	var u teamOneUser
	if err := s.db.GetContext(ctx, &u, teamOneUserSQL, handle); err != nil {
		if isNoRows(err) {
			return TeamOneCred{}, false, nil
		}
		return TeamOneCred{}, false, fmt.Errorf("platformstore: team #1 credentials: %w", err)
	}
	// A deleted account signs in nowhere, the legacy login included, until it is restored.
	disabled := u.Status == UserDisabled || u.Status == UserDeleted || u.Member != "active"
	return TeamOneCred{Hash: u.Hash, Gen: u.Gen, Disabled: disabled, Owner: u.Role == "owner"}, true, nil
}

// LegacyCredGen is the credential generation a legacy team #1 token must carry to be valid: the
// linked platform user's credential_gen while the account and its team #1 membership are active,
// else LegacyGenGone — also for an admins row with no platform user in team #1 behind it (Codex on
// #183, finding 8: a removal whose row disable failed leaves such a row; it must not keep working).
func (s *Store) LegacyCredGen(ctx context.Context, handle string) (int64, error) {
	var rows []struct {
		Gen     int64  `db:"credential_gen"`
		Account string `db:"account"`
		Member  string `db:"status"`
	}
	if err := s.db.SelectContext(ctx, &rows, `SELECT u.credential_gen, u.status AS account, m.status
FROM platform_user u JOIN team_member m ON m.user_id = u.id AND m.team_id = 1
WHERE u.handle = ?`, handle); err != nil {
		return 0, fmt.Errorf("platformstore: credential generation: %w", err)
	}
	if len(rows) == 0 || rows[0].Member != "active" || rows[0].Account != UserActive {
		return LegacyGenGone, nil
	}
	return rows[0].Gen, nil
}

// LinkTeamOneAdmin gives a team #1 admin created in the admin panel its control-plane account, in
// one transaction: a free handle → a new platform user (no email) with a team #1 membership (owner
// for super, else member). A handle any platform user already has → ErrHandleTaken and nothing
// changes, whether or not that person was ever in team #1: creating an account never sets an
// existing person's password (it is theirs in every team they belong to), and a person removed
// from team #1 or whose account was deleted comes back only through a new invite.
func (s *Store) LinkTeamOneAdmin(ctx context.Context, handle, hash string, super bool, now time.Time) (CredentialChange, error) {
	handle = strings.TrimSpace(handle)
	if handle == "" || len(handle) > 64 {
		return CredentialChange{}, fmt.Errorf("platformstore: admin handle %q does not fit", handle)
	}
	if strings.TrimSpace(hash) == "" {
		return CredentialChange{}, fmt.Errorf("platformstore: empty password hash")
	}
	var c CredentialChange
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		c = CredentialChange{}
		_, err := shareTeamOneTx(ctx, tx)
		if err != nil {
			return err
		}
		var u struct {
			ID int64 `db:"id"`
		}
		err = tx.GetContext(ctx, &u, `SELECT id FROM platform_user WHERE handle = ? FOR UPDATE`, handle)
		switch {
		case err == nil:
			return ErrHandleTaken
		case isNoRows(err):
			res, err := tx.ExecContext(ctx, `INSERT INTO platform_user (email, handle, password_hash, status, created_at)
VALUES (NULL, ?, ?, 'active', ?)`, handle, hash, now.UTC())
			if err != nil {
				return fmt.Errorf("platformstore: insert team #1 user: %w", err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				return fmt.Errorf("platformstore: team #1 user id: %w", err)
			}
			// One namespace (P0 §3.1): a handle someone shows as their @username is taken too.
			held, err := publicUsernameHeldTx(ctx, tx, handle)
			if err != nil {
				return err
			}
			if held {
				return ErrHandleTaken
			}
			role := "member"
			if super {
				role = "owner"
			}
			// A new team #1 member owes its first entry (P0 §4).
			if _, err := tx.ExecContext(ctx, `INSERT INTO team_member (team_id, user_id, role, status, entry_pending, created_at)
VALUES (1, ?, ?, 'active', 1, ?)`, id, role, now.UTC()); err != nil {
				return fmt.Errorf("platformstore: team #1 member: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("platformstore: find user: %w", err)
		}
	})
	if err != nil {
		return CredentialChange{}, err
	}
	return c, nil
}
