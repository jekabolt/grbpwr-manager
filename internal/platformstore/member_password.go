package platformstore

import (
	"context"
	"errors"
	"fmt"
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
)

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
	// Reset: the hourly letter cap of the address and the reset letter (platformauth.ResetLetter).
	MaxPerHour int
	Letter     MakeLetter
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
// the team FOR SHARE and active (a deleted or missing one is not found, a suspended one read-only),
// the actor an active owner (or operator) of it, the target not the actor, the target's membership
// active FOR UPDATE, the target's account FOR UPDATE and active. Lock order team, member rows,
// account: the same as the joins (team, account) never wait in a cycle with it.
func memberPasswordTargetTx(ctx context.Context, tx *sqlx.Tx, p MemberPasswordParams) (User, TeamBrief, error) {
	var team TeamBrief
	st, err := shareTeamTx(ctx, tx, p.TeamID)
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
	if err := checkActorTx(ctx, tx, p.TeamID, p.Actor); err != nil {
		return User{}, team, err
	}
	if p.Actor.UserID == p.UserID {
		return User{}, team, ErrSelfTarget
	}
	var n int
	if err := tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM team_member WHERE team_id = ? AND user_id = ? AND status = 'active' FOR UPDATE`,
		p.TeamID, p.UserID); err != nil {
		return User{}, team, fmt.Errorf("platformstore: lock member: %w", err)
	}
	if n == 0 {
		return User{}, team, ErrNotMember
	}
	u, err := lockUserByID(ctx, tx, p.UserID)
	if errors.Is(err, ErrUserNotFound) {
		return User{}, team, ErrNotMember
	}
	if err != nil {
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

// SendMemberReset queues the «forgot password» letter (the same token and letter as
// RequestPasswordReset) for a member of the team, on an owner's request. Nothing about the account
// changes until the member uses the letter. Refused: ErrNoEmail (no address to send to),
// ErrLetterCap (the address got the hourly maximum), and the shared checks of
// memberPasswordTargetTx. Answers the member's handle.
func (s *Store) SendMemberReset(ctx context.Context, p MemberPasswordParams) (string, error) {
	if p.Letter == nil {
		return "", errors.New("platformstore: member reset without a letter")
	}
	var handle string
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		u, _, err := memberPasswordTargetTx(ctx, tx, p)
		if err != nil {
			return err
		}
		if !u.Email.Valid || u.Email.String == "" {
			return ErrNoEmail
		}
		if err := letterCapTx(ctx, tx, u.Email.String, p.Now, p.MaxPerHour); err != nil {
			return err
		}
		if err := sendLetterTx(ctx, tx, u.ID, nil, u.Email.String, p.Letter, p.Now); err != nil {
			return err
		}
		handle = u.Handle
		return nil
	})
	return handle, err
}

// SetMemberPassword sets a member's password on an owner's request, in one transaction: the
// shared checks of memberPasswordTargetTx; passwordSetAllowed under lock (the account's other
// memberships read FOR SHARE, so a join committing at the same time is either seen or waits) else
// ErrMemberElsewhere; then the one credential write (changeCredentialsTx: new hash, credential_gen
// + 1, every live session revoked, hand-offs, sign-in codes and verify letters expired), and the
// «password changed» letter naming the owner and the team when the account has an email.
func (s *Store) SetMemberPassword(ctx context.Context, p MemberPasswordParams) (MemberPasswordChange, error) {
	if p.Hash == "" || IsUnusableHash(p.Hash) {
		return MemberPasswordChange{}, errors.New("platformstore: member password without a usable hash")
	}
	var out MemberPasswordChange
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		out = MemberPasswordChange{}
		u, team, err := memberPasswordTargetTx(ctx, tx, p)
		if err != nil {
			return err
		}
		var others int
		if err := tx.GetContext(ctx, &others, `SELECT COUNT(*) FROM team_member o WHERE o.user_id = ? AND `+otherTeamWhere+` FOR SHARE`,
			u.ID, p.TeamID); err != nil {
			return fmt.Errorf("platformstore: other teams: %w", err)
		}
		if !passwordSetAllowed(u.IsOperator, others) {
			return ErrMemberElsewhere
		}
		c, err := changeCredentialsTx(ctx, tx, u.ID, p.Hash, p.Now)
		if err != nil {
			return err
		}
		out.Handle, out.SIDs, out.Gen = u.Handle, c.SIDs, c.Gen
		out.TeamOne = p.TeamID == tenant.TeamOneID
		if u.Email.Valid && u.Email.String != "" {
			if err := insertLetterTx(ctx, tx, Letter{To: u.Email.String, Template: "password_set", TeamName: team.Name,
				Slug: team.Slug, From: p.From, Link: p.Link, TeamID: p.TeamID}, p.Now); err != nil {
				return err
			}
			out.Lettered = true
		}
		return nil
	})
	return out, err
}
