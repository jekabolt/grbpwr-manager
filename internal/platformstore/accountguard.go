package platformstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// AccountGuard is one write of a legacy account handler in teams mode (AdminService accounts:
// enable or disable, rights of a row with no active membership, password reset) on the admins row of
// Handle in team TeamID, made by Actor.
type AccountGuard struct {
	TeamID int64
	Handle string
	Actor  Actor
	// LetsIn: the write can let the person work again (enable the row, write rights, set a password).
	// A person whose membership in the team is no longer active (removed, left, frozen, still joining)
	// is refused it with ErrNotMember: only a new invite brings them back.
	LetsIn bool
}

// accountTarget is the membership behind an AccountGuard's handle.
type accountTarget struct {
	UserID int64
	// Found: the handle has a membership in the team, of any status.
	Found bool
	// Active: that membership is active.
	Active bool
}

// guardAccountTx is the guard of a legacy account write, in the order of every people change: the
// team row FOR UPDATE (lockTeamTx: a creator recorded meanwhile waits for this write), the actor
// (checkActorTx), the handle's membership FOR UPDATE, then the creator guard on an active one
// (checkCreatorTx). A handle with no membership in the team is an admins row no person stands behind
// (the legacy rules apply to it): Found=false, nothing refused.
func guardAccountTx(ctx context.Context, tx *sqlx.Tx, g AccountGuard) (accountTarget, error) {
	if _, err := lockTeamTx(ctx, tx, g.TeamID); err != nil {
		return accountTarget{}, err
	}
	if err := checkActorTx(ctx, tx, g.TeamID, g.Actor); err != nil {
		return accountTarget{}, err
	}
	var rows []struct {
		UserID int64  `db:"user_id"`
		Role   string `db:"role"`
		Status string `db:"status"`
	}
	if err := tx.SelectContext(ctx, &rows, `SELECT m.user_id, m.role, m.status FROM team_member m
JOIN platform_user u ON u.id = m.user_id WHERE m.team_id = ? AND u.handle = ? FOR UPDATE OF m`,
		g.TeamID, strings.TrimSpace(g.Handle)); err != nil {
		return accountTarget{}, fmt.Errorf("platformstore: lock account membership: %w", err)
	}
	if len(rows) == 0 {
		return accountTarget{}, nil
	}
	m := rows[0]
	t := accountTarget{UserID: m.UserID, Found: true, Active: m.Status == "active"}
	if !t.Active {
		if g.LetsIn {
			return accountTarget{}, ErrNotMember
		}
		return t, nil
	}
	if err := checkCreatorTx(ctx, tx, g.TeamID, m.UserID, m.Role == "owner", g.Actor); err != nil {
		return accountTarget{}, err
	}
	return t, nil
}

// GuardAccountWrite runs write — the team database's admins row write of a legacy account handler
// — inside one control-plane transaction that first takes guardAccountTx: the team row lock every
// people change and SetTeamCreator take, the actor, the membership and the creator guard, all
// re-checked under it. The team database write is the inner one (control plane outer, as everywhere).
// A guard refusal writes nothing: ErrTeamNotFound, ErrNotOwner, ErrNotMember (LetsIn on a membership
// that is not active), ErrCreatorTarget, ErrNoCreator.
func (s *Store) GuardAccountWrite(ctx context.Context, g AccountGuard, write func() error) error {
	return s.inTx(ctx, func(tx *sqlx.Tx) error {
		if _, err := guardAccountTx(ctx, tx, g); err != nil {
			return err
		}
		return write()
	})
}

// ResetMemberPassword is an admin setting another team #1 member's password (AdminService
// ResetAccountPassword in teams mode): in one transaction guardAccountTx (LetsIn) — so the team's
// creator, and every owner while the team has no live creator, is refused to anyone but themself and
// an operator — then changeCredentialsTx (hash, credential_gen + 1, every session revoked, hand-offs
// expired). Only an ACTIVE team #1 membership is reset: ErrUserNotFound when no team #1 membership
// of any status has the handle (an admins row with no linked platform user), ErrNotMember when it is
// not active (a removed person's password is theirs, in every other team).
func (s *Store) ResetMemberPassword(ctx context.Context, g AccountGuard, hash string, now time.Time) (CredentialChange, error) {
	if g.TeamID != tenant.TeamOneID {
		return CredentialChange{}, errors.New("platformstore: a member password reset is team #1's")
	}
	if strings.TrimSpace(hash) == "" {
		return CredentialChange{}, errors.New("platformstore: empty password hash")
	}
	g.LetsIn = true
	var c CredentialChange
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		c = CredentialChange{}
		t, err := guardAccountTx(ctx, tx, g)
		if err != nil {
			return err
		}
		if !t.Found {
			return ErrUserNotFound
		}
		c, err = changeCredentialsTx(ctx, tx, t.UserID, hash, now)
		return err
	})
	if err != nil {
		return CredentialChange{}, err
	}
	return c, nil
}
