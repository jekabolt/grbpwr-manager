package platformstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

var (
	// ErrInviteExpired: the invite's link has expired; its access is changed after a resend (key
	// invite_expired).
	ErrInviteExpired = errors.New("platformstore: invite expired")
	// ErrInviteChanged: the invite's role or rights kept changing while it was being accepted, more
	// rounds than the accept re-stages (key invite_changed). Nothing was consumed: the same link
	// runs again.
	ErrInviteChanged = errors.New("platformstore: invite changed during accept")
)

// inviteAccessRounds is how many times one accept stages the member's row: the first, plus a
// re-stage for each change of the invite's access found at the accept commit.
const inviteAccessRounds = 3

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
// An accept that commits first consumed the invite (ErrInviteNotFound here). One that reserved and
// staged the old access before this commit finds the change at its accept commit and stages again
// with what is saved here (AcceptInvite): the member never joins with access the owner replaced.
func (s *Store) SetInviteAccess(ctx context.Context, p InviteAccessParams) (TeamInvite, error) {
	var out TeamInvite
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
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

// sameAccess: the invite locked at the accept commit carries the role and rights step 2 staged.
func sameAccess(locked, staged Invite) bool {
	return locked.Role == staged.Role && bytes.Equal(locked.Permissions, staged.Permissions)
}
