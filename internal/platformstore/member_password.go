package platformstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// An owner's password actions on a member (accounts-flow S2): send the «forgot password» letter, or
// set the password at once.
var (
	// ErrMemberElsewhere: SetMemberPassword refused — the member is in another team or is a
	// platform operator (passwordSetAllowed).
	ErrMemberElsewhere = errors.New("platformstore: member is in another team")
	// ErrNoEmail: SendMemberReset refused — the member's account has no email.
	ErrNoEmail = errors.New("platformstore: member has no email")
	// ErrSelfTarget: an owner's password action names the owner's own account (that password lives
	// in the profile).
	ErrSelfTarget = errors.New("platformstore: own account")
	// ErrResetPasswordFirst: the account's password was set by a team owner and has not been reset
	// by letter or code since (platform_user.password_set_team): it joins, creates and links nothing
	// outside that team (teamSetElsewhere).
	ErrResetPasswordFirst = errors.New("platformstore: a team owner set this password: reset it by letter first")
	// ErrMemberPasswordCap: the team already took MemberPasswordPairCap actions of this kind on this
	// member in the last hour.
	ErrMemberPasswordCap = errors.New("platformstore: member password actions over the hourly cap")
)

const (
	// MemberPasswordPairCap is how many actions of one kind (set, or reset letter) one team may take
	// on one member per memberPasswordPairWindow, counted from platform_audit under the member's
	// account lock: the same for every owner, every server and across restarts.
	MemberPasswordPairCap    = 3
	memberPasswordPairWindow = time.Hour

	auditMemberPasswordSet   = "member_password_set"
	auditMemberPasswordReset = "member_password_reset"
)

// teamSetElsewhere is the mark's one rule: an account whose password an owner of team T set
// (SetMemberPassword writes the mark, a reset by letter or code clears it, resetTx) is refused
// ErrResetPasswordFirst for anything that would put it in a team other than T: accepting an
// invite, a join by link or request and its approval, a team of its own (teamID 0: none is T),
// linking a Google identity (0 too; the link also refuses the mark's trail, CompleteGoogleLink).
// T's owner knows the password, and the account is one account
// across every team it belongs to. Read on the account row locked FOR SHARE or FOR UPDATE: the set
// writes the mark under FOR UPDATE, so a join either sees it or commits first (and then the set
// sees the membership: ErrMemberElsewhere).
func teamSetElsewhere(u User, teamID int64) error {
	if u.PasswordSetTeam.Valid && u.PasswordSetTeam.Int64 != teamID {
		return ErrResetPasswordFirst
	}
	return nil
}

// otherTeamWhere is what counts as another team of an account, on team_member o (one bind: the
// team id): any membership outside the team, whatever that team's status, in any state but removed
// (active, joining, frozen: an account delete or a team wipe still pending). Read by
// PasswordSettable and SetMemberPassword, the two inputs of passwordSetAllowed.
const otherTeamWhere = `o.team_id <> ? AND o.status <> 'removed'`

// passwordSetAllowed is the one rule of SetMemberPassword and of the people list's
// can_set_password: an owner may set the password only of an account that is in no other team and
// is not a platform operator. A password set by an owner is known to that owner, and the account is
// one account across every team it belongs to, so a set password must not open any team but the
// owner's own. To change who may be set, change this function (and otherTeamsSQL for what counts as
// another team); both readers follow.
func passwordSetAllowed(operator bool, otherTeams int) bool {
	return !operator && otherTeams == 0
}

// PasswordSettable answers, for each account id, whether passwordSetAllowed holds in the team: the
// people list's can_set_password (the owner and self parts of the flag are the caller's). A plain
// read; SetMemberPassword re-checks under lock.
func (s *Store) PasswordSettable(ctx context.Context, teamID int64, userIDs []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(userIDs))
	for start := 0; start < len(userIDs); start += maxPeopleBatch {
		batch := userIDs[start:min(start+maxPeopleBatch, len(userIDs))]
		q, args, err := sqlx.In(`SELECT u.id, u.is_operator,
 (SELECT COUNT(*) FROM team_member o WHERE o.user_id = u.id AND `+otherTeamWhere+`) AS other_teams
FROM platform_user u WHERE u.id IN (?)`, teamID, batch)
		if err != nil {
			return nil, fmt.Errorf("platformstore: password settable: %w", err)
		}
		var rows []struct {
			ID         int64 `db:"id"`
			Operator   bool  `db:"is_operator"`
			OtherTeams int   `db:"other_teams"`
		}
		if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
			return nil, fmt.Errorf("platformstore: password settable: %w", err)
		}
		for _, r := range rows {
			out[r.ID] = passwordSetAllowed(r.Operator, r.OtherTeams)
		}
	}
	return out, nil
}

// MemberPasswordParams is one owner password action on a member of the team.
type MemberPasswordParams struct {
	TeamID, UserID int64
	Actor          Actor
	Now            time.Time
	// Set: the new password's hash, the letter's "by" name and its sign-in link (the team's home).
	Hash, From, Link string
	// Reset: the address's hourly cap of reset letters since the account's last password change
	// (resetRoomTx; twice it in all) and the reset letter (platformauth.ResetLetter).
	MaxPerHour int
	Letter     MakeLetter
	// The audit row, written in the same transaction: the caller's IP and whether the caller is an
	// entered operator.
	IP       string
	Operator bool
}

// MemberPasswordChange is a committed SetMemberPassword.
type MemberPasswordChange struct {
	Handle string
	// SIDs are every live session of the account, revoked in the same transaction (drop them from
	// the edge cache); Gen is the new credential generation.
	SIDs []string
	Gen  int64
	// TeamOne: the team is team #1, so its admins row must mirror the new hash.
	TeamOne bool
	// Lettered: the account has an email and the «password changed» letter is queued.
	Lettered bool
}

// memberPasswordTargetTx runs the checks both actions share, in this order and under these locks:
// the team FOR UPDATE (lockTeamTx: the lock every people change and SetTeamCreator take, so the
// creator judged here is the one the action commits under) and active (a deleted or missing one is
// not found, a suspended one read-only), the target's account FOR UPDATE, then the actor's and the
// target's membership rows FOR UPDATE in one statement, the actor an active owner (or operator) of
// the team, the target not the actor, the target's membership active and account active, the
// creator guard (checkCreatorTx: the team's creator, and every owner while a recorded creator is
// not live, is refused to other owners; an operator still may). Lock order team → account →
// membership, as the joins take it: a join holds the account and asks for the membership row, so a
// membership row held while waiting for the account was a deadlock. Both rows in one statement are
// taken in index order, so two owners acting on each other at once wait in line. The checks keep
// their old precedence (not an owner before not a member). The team status reads plainly before the
// account lock, so both actions run in inTxFresh: their caps count after it.
func memberPasswordTargetTx(ctx context.Context, tx *sqlx.Tx, p MemberPasswordParams, rowsLocked func(teamID int64)) (User, TeamBrief, error) {
	var team TeamBrief
	st, err := lockTeamTx(ctx, tx, p.TeamID)
	if errors.Is(err, ErrTeamNotFound) {
		st, err = "", nil
	}
	if err != nil {
		return User{}, team, err
	}
	switch st {
	case "", "deleted":
		return User{}, team, ErrTeamNotFound
	case "suspended":
		return User{}, team, ErrTeamReadOnly
	case "active":
	default:
		return User{}, team, ErrWrongTeamStatus
	}
	if p.Actor.UserID == p.UserID {
		if err := checkActorTx(ctx, tx, p.TeamID, p.Actor); err != nil {
			return User{}, team, err
		}
		return User{}, team, ErrSelfTarget
	}
	u, uerr := lockUserByID(ctx, tx, p.UserID)
	if uerr != nil && !errors.Is(uerr, ErrUserNotFound) {
		return User{}, team, uerr
	}
	var rows int
	if err := tx.GetContext(ctx, &rows, `SELECT COUNT(*) FROM team_member WHERE team_id = ? AND user_id IN (?, ?) FOR UPDATE`,
		p.TeamID, p.Actor.UserID, p.UserID); err != nil {
		return User{}, team, fmt.Errorf("platformstore: lock members: %w", err)
	}
	if rowsLocked != nil {
		rowsLocked(p.TeamID)
	}
	if err := checkActorTx(ctx, tx, p.TeamID, p.Actor); err != nil {
		return User{}, team, err
	}
	var roles []string
	if err := tx.SelectContext(ctx, &roles, `SELECT role FROM team_member WHERE team_id = ? AND user_id = ? AND status = 'active'`,
		p.TeamID, p.UserID); err != nil {
		return User{}, team, fmt.Errorf("platformstore: member: %w", err)
	}
	if len(roles) == 0 || uerr != nil {
		return User{}, team, ErrNotMember
	}
	if err := checkCreatorTx(ctx, tx, p.TeamID, p.UserID, roles[0] == "owner", p.Actor); err != nil {
		return User{}, team, err
	}
	if u.Status != UserActive {
		return User{}, team, ErrNotMember
	}
	if err := tx.GetContext(ctx, &team, `SELECT id, slug, name, status FROM team WHERE id = ?`, p.TeamID); err != nil {
		return User{}, team, fmt.Errorf("platformstore: team: %w", err)
	}
	return u, team, nil
}

// passwordAction is who takes an owner-side password action on an account and where: the team, the
// person acting, the request's IP, whether that person is an entered operator, and which door
// (Via, written to the audit; "" is the team's people screen). It feeds the cap and the audit of
// both actions and the whole of setOthersPasswordTx.
type passwordAction struct {
	TeamID, ActorID int64
	IP              string
	Operator        bool
	Via             string
	Now             time.Time
	// The set: the new hash, the letter's "by" name and its sign-in link.
	Hash, From, Link string
}

func (p MemberPasswordParams) action() passwordAction {
	return passwordAction{TeamID: p.TeamID, ActorID: p.Actor.UserID, IP: p.IP, Operator: p.Operator, Now: p.Now,
		Hash: p.Hash, From: p.From, Link: p.Link}
}

// memberPasswordCapTx refuses ErrMemberPasswordCap when the team already took MemberPasswordPairCap
// actions of this kind on this account inside the window, through any door. Called with the
// account locked FOR UPDATE inside inTxFresh, so two calls at once count one after the other.
func memberPasswordCapTx(ctx context.Context, tx *sqlx.Tx, a passwordAction, userID int64, action string) error {
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM platform_audit
WHERE team_id = ? AND action = ? AND created_at > ? AND JSON_UNQUOTE(JSON_EXTRACT(detail, '$.target_user')) = ?`,
		a.TeamID, action, a.Now.UTC().Add(-memberPasswordPairWindow), strconv.FormatInt(userID, 10)); err != nil {
		return fmt.Errorf("platformstore: count member password actions: %w", err)
	}
	if n >= MemberPasswordPairCap {
		return ErrMemberPasswordCap
	}
	return nil
}

// memberPasswordAuditTx writes the action's audit row in the action's own transaction: a committed
// set or letter always has its row, and the row is what memberPasswordCapTx counts.
func memberPasswordAuditTx(ctx context.Context, tx *sqlx.Tx, a passwordAction, action string, u User, extra map[string]string) error {
	detail := map[string]string{"handle": u.Handle, "target_user": strconv.FormatInt(u.ID, 10)}
	for k, v := range extra {
		detail[k] = v
	}
	if a.Operator {
		detail["operator"] = "true"
	}
	if a.Via != "" {
		detail["via"] = a.Via
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("platformstore: audit detail: %w", err)
	}
	var ip any
	if a.IP != "" {
		ip = a.IP
		if len(a.IP) > 45 {
			ip = a.IP[:45]
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform_audit (actor_user_id, team_id, action, detail, ip, created_at)
VALUES (?, ?, ?, ?, ?, ?)`, nullID(a.ActorID), a.TeamID, action, string(b), ip, a.Now.UTC()); err != nil {
		return fmt.Errorf("platformstore: audit %s: %w", action, err)
	}
	return nil
}

// setOthersPasswordTx is the one way a person sets another account's password, whatever the door:
// the team's people screen (SetMemberPassword), the team #1 accounts screen (ResetTeamOneByAdmin) and
// the team #1 account re-created over a linked handle (LinkTeamOneAdmin). In order:
// passwordSetAllowed under lock (the account's other memberships read FOR SHARE, so a join
// committing at the same time is either seen or waits) else ErrMemberElsewhere; the team's hourly
// cap on this account (memberPasswordCapTx); the one credential write (changeCredentialsTx: new
// hash, credential_gen + 1, every live session revoked, hand-offs, sign-in codes, verify and reset
// letters expired); the mark (teamSetElsewhere); the «password changed» letter naming the person and
// the team when the account has an email; the audit row. The caller locked the team FOR SHARE, then
// the account FOR UPDATE (lock order team, account, member rows: the joins' order), and decided who
// may act through its door. A new rule about whose password may be set (the team creator's
// protection included) goes here, and every door follows. Answers the change and whether the
// letter was queued.
func setOthersPasswordTx(ctx context.Context, tx *sqlx.Tx, u User, team TeamBrief, a passwordAction) (CredentialChange, bool, error) {
	if a.Hash == "" || IsUnusableHash(a.Hash) {
		return CredentialChange{}, false, errors.New("platformstore: a password set without a usable hash")
	}
	var others int
	if err := tx.GetContext(ctx, &others, `SELECT COUNT(*) FROM team_member o WHERE o.user_id = ? AND `+otherTeamWhere+` FOR SHARE`,
		u.ID, a.TeamID); err != nil {
		return CredentialChange{}, false, fmt.Errorf("platformstore: other teams: %w", err)
	}
	if !passwordSetAllowed(u.IsOperator, others) {
		return CredentialChange{}, false, ErrMemberElsewhere
	}
	if err := memberPasswordCapTx(ctx, tx, a, u.ID, auditMemberPasswordSet); err != nil {
		return CredentialChange{}, false, err
	}
	c, err := changeCredentialsTx(ctx, tx, u.ID, a.Hash, a.Now)
	if err != nil {
		return CredentialChange{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET password_set_team = ?, password_set_by = ?, password_set_at = ?
WHERE id = ?`, a.TeamID, nullID(a.ActorID), a.Now.UTC(), u.ID); err != nil {
		return CredentialChange{}, false, fmt.Errorf("platformstore: mark team-set password: %w", err)
	}
	lettered := false
	if u.Email.Valid && u.Email.String != "" {
		from := a.From
		if from == "" {
			from = team.Name
		}
		// No team_id: a letter about the account's own security goes whatever becomes of the team
		// (the outbox fails a queued team letter once its team is not active). The team's name
		// and address stay in the payload, only as text.
		if err := insertLetterTx(ctx, tx, Letter{To: u.Email.String, Template: "password_set", TeamName: team.Name,
			Slug: team.Slug, From: from, Link: a.Link}, a.Now); err != nil {
			return CredentialChange{}, false, err
		}
		lettered = true
	}
	if err := memberPasswordAuditTx(ctx, tx, a, auditMemberPasswordSet, u, map[string]string{"letter": strconv.FormatBool(lettered)}); err != nil {
		return CredentialChange{}, false, err
	}
	return c, lettered, nil
}

// SendMemberReset queues the «forgot password» letter (the same token and letter as
// RequestPasswordReset) for a member of the team, on an owner's request. Nothing about the account
// changes until the member uses the letter. Refused: ErrNoEmail (no address to send to),
// ErrLetterCap (no room under the address's reset caps, resetRoomTx: invites and other letters
// do not count), ErrMemberPasswordCap
// (the team's hourly maximum on this member), and the shared checks of memberPasswordTargetTx. The audit row goes in
// the same transaction. Answers the member's handle.
func (s *Store) SendMemberReset(ctx context.Context, p MemberPasswordParams) (string, error) {
	if p.Letter == nil {
		return "", errors.New("platformstore: member reset without a letter")
	}
	var handle string
	err := s.inTxFreshRetry(ctx, func(tx *sqlx.Tx) error {
		handle = ""
		u, _, err := memberPasswordTargetTx(ctx, tx, p, s.hooks.memberRowsLocked)
		if err != nil {
			return err
		}
		if !u.Email.Valid || u.Email.String == "" {
			return ErrNoEmail
		}
		at, room, err := resetRoomTx(ctx, tx, u, p.Now, p.MaxPerHour)
		if err != nil {
			return err
		}
		if !room {
			return ErrLetterCap
		}
		if err := memberPasswordCapTx(ctx, tx, p.action(), u.ID, auditMemberPasswordReset); err != nil {
			return err
		}
		if err := sendResetLetterTx(ctx, tx, u, p.Letter, p.Now, at); err != nil {
			return err
		}
		handle = u.Handle
		return memberPasswordAuditTx(ctx, tx, p.action(), auditMemberPasswordReset, u, nil)
	})
	return handle, err
}

// SetMemberPassword sets a member's password on an owner's request, in one transaction: the
// shared checks of memberPasswordTargetTx, then setOthersPasswordTx (the one guarded set: other
// teams, cap, credential write, mark, letter, audit).
func (s *Store) SetMemberPassword(ctx context.Context, p MemberPasswordParams) (MemberPasswordChange, error) {
	if p.Hash == "" || IsUnusableHash(p.Hash) {
		return MemberPasswordChange{}, errors.New("platformstore: member password without a usable hash")
	}
	var out MemberPasswordChange
	err := s.inTxFreshRetry(ctx, func(tx *sqlx.Tx) error {
		out = MemberPasswordChange{}
		u, team, err := memberPasswordTargetTx(ctx, tx, p, s.hooks.memberRowsLocked)
		if err != nil {
			return err
		}
		c, lettered, err := setOthersPasswordTx(ctx, tx, u, team, p.action())
		if err != nil {
			return err
		}
		out.Handle, out.SIDs, out.Gen, out.Lettered = u.Handle, c.SIDs, c.Gen, lettered
		out.TeamOne = p.TeamID == tenant.TeamOneID
		return nil
	})
	return out, err
}
