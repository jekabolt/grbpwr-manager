package platformstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// ErrInviteExpired: the invite's link has expired; its access is changed after a resend (key
// invite_expired).
var ErrInviteExpired = errors.New("platformstore: invite expired")

// InviteAccessParams is one change of a pending invite's role and rights.
type InviteAccessParams struct {
	TeamID, InviteID int64
	Role             string
	Permissions      []byte // JSON [{"section":"…","access":"read|write"}]
	// Actor changes it (re-checked under lock).
	Actor Actor
	Now   time.Time
}

// SetInviteAccess replaces a pending invite's role and rights. No letter: the token (its link), the
// expiry, the sender and the name stay. Pending = not accepted, not revoked (ErrInviteNotFound) and
// not expired (ErrInviteExpired); ErrNotOwner, ErrTeamNotFound, ErrWrongTeamStatus.
//
// Against an accept of the same invite: the team row then the invite row, the accept's lock order.
// The accept stages the member's row inside the commit that consumes the invite, under that invite
// lock: an accept that locks first consumed the invite (ErrInviteNotFound here, after it); one that
// locks after this commit stages what is saved here (AcceptInvite). The member never joins with
// access the owner replaced. A deadlock victim is retried (inTxRetry), then ErrTryAgain.
func (s *Store) SetInviteAccess(ctx context.Context, p InviteAccessParams) (TeamInvite, error) {
	var out TeamInvite
	err := s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		out = TeamInvite{}
		if err := lockActiveTeamTx(ctx, tx, p.TeamID); err != nil {
			return err
		}
		if err := checkActorTx(ctx, tx, p.TeamID, p.Actor); err != nil {
			return err
		}
		var expires time.Time
		if err := tx.GetContext(ctx, &expires, `SELECT expires_at FROM team_invite
WHERE id = ? AND team_id = ? AND accepted_at IS NULL AND revoked_at IS NULL FOR UPDATE`, p.InviteID, p.TeamID); err != nil {
			if isNoRows(err) {
				return ErrInviteNotFound
			}
			return fmt.Errorf("platformstore: lock invite: %w", err)
		}
		if !expires.After(p.Now) {
			return ErrInviteExpired
		}
		if _, err := tx.ExecContext(ctx, `UPDATE team_invite SET role = ?, permissions = ? WHERE id = ?`,
			p.Role, string(p.Permissions), p.InviteID); err != nil {
			return fmt.Errorf("platformstore: invite access: %w", err)
		}
		if err := tx.GetContext(ctx, &out, openInviteSelect+` AND i.id = ?`, p.TeamID, p.InviteID); err != nil {
			return fmt.Errorf("platformstore: read invite: %w", err)
		}
		return nil
	})
	return out, err
}
