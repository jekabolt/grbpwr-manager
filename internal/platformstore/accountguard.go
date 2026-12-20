package platformstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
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

// guardAccountTx is the guard of a legacy account write, in the joins' lock order (team → account →
// membership): the team row FOR UPDATE (lockTeamTx: a creator recorded meanwhile waits for this
// write), the handle's account FOR UPDATE, the actor (checkActorTx, its membership row), the handle's
// membership FOR UPDATE, then the creator guard on an active one (checkCreatorTx). A join of the same
// person holds the account and then asks for the membership, so neither waits on the other in a
// cycle. A handle with no membership in the team is an admins row no person stands behind (the legacy
// rules apply to it): Found=false, nothing refused.
func guardAccountTx(ctx context.Context, tx *sqlx.Tx, g AccountGuard) (accountTarget, error) {
	if _, err := lockTeamTx(ctx, tx, g.TeamID); err != nil {
		return accountTarget{}, err
	}
	var ids []int64
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM platform_user WHERE handle = ? FOR UPDATE`,
		strings.TrimSpace(g.Handle)); err != nil {
		return accountTarget{}, fmt.Errorf("platformstore: lock account: %w", err)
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
// that is not active), ErrCreatorTarget, ErrNoCreator. A deadlock victim is retried (inTxRetry),
// then ErrTryAgain: the guard's locks are the only waits, so a victim dies before write ran, or
// inside write's own team database statement, which rolled back; write runs again from the top.
func (s *Store) GuardAccountWrite(ctx context.Context, g AccountGuard, write func() error) error {
	return s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		if _, err := guardAccountTx(ctx, tx, g); err != nil {
			return err
		}
		return write()
	})
}
