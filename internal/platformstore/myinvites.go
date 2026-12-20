package platformstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
)

// The header's `join` (accounts-flow C2b, the owner's «аккаунт в том же списке»): a person already
// signed in sees the teams they are invited to in the same list as their own teams and joins one
// from the site, with their root session instead of the invite's letter and their password.

// MyInvite is a team the account is invited to.
type MyInvite struct {
	TeamID  int64  `db:"team_id"`
	Slug    string `db:"slug"`
	Name    string `db:"name"`
	LogoSHA string `db:"logo_sha"`
}

// MyInvites lists the teams the active account userID is invited to: a live invite (not accepted,
// revoked or expired at now) addressed to the account's email, verified, in an active team the
// account is not an active member of; one entry per team, by name. A pending, disabled or deleted
// account, or one whose email is not verified, has none.
func (s *Store) MyInvites(ctx context.Context, userID int64, now time.Time) ([]MyInvite, error) {
	var out []MyInvite
	if err := s.db.SelectContext(ctx, &out, `SELECT t.id AS team_id, t.slug, t.name, COALESCE(l.sha256, '') AS logo_sha
FROM platform_user u
JOIN team_invite i ON i.email = u.email
JOIN team t ON t.id = i.team_id
LEFT JOIN team_logo l ON l.team_id = t.id
WHERE u.id = ? AND u.status = 'active' AND u.email_verified_at IS NOT NULL
  AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > ?
  AND t.status = 'active'
  AND NOT EXISTS (SELECT 1 FROM team_member m WHERE m.team_id = t.id AND m.user_id = u.id AND m.status = 'active')
GROUP BY t.id, t.slug, t.name, l.sha256
ORDER BY t.name, t.id`, userID, now.UTC()); err != nil {
		return nil, fmt.Errorf("platformstore: my invites: %w", err)
	}
	return out, nil
}

// RootAccept is the proof an accept without the letter carries (AcceptParams.Root): the account a
// root session the caller authenticated belongs to. The invite must be addressed to that account's
// email, verified; the root session must still be live, unrevoked and opened after NotBefore.
type RootAccept struct {
	UserID    int64
	SID       string
	NotBefore time.Time
}

// MyAcceptParams is AcceptMyInvite's request: the account and its root session, the team's
// address, and Handoff, Stage and Enable as in AcceptParams (Handoff.ParentSID is set to Root.SID).
type MyAcceptParams struct {
	Root    RootAccept
	Slug    string
	Now     time.Time
	Handoff NewToken
	Stage   func(ctx context.Context, team tenant.Team, inv Invite, handle string) error
	Enable  func(ctx context.Context, inv Invite, userID int64, handle string) (bool, error)
}

// AcceptMyInvite joins the team at Slug with the newest live invite addressed to the account's
// email: AcceptInvite's three steps, the root session in place of the password (AcceptParams.Root),
// so the role, the rights, the staged row and the first entry are the letter's. The hand-off it
// inserts hangs off the root session (ParentSID): the root's sign-out spends it. ErrTokenInvalid
// when the account has no live invite to that team (or it is not the account's to accept), else
// AcceptInvite's refusals (ErrTeamReadOnly, ErrAlreadyMember, ErrResetPasswordFirst, ErrTryAgain).
func (s *Store) AcceptMyInvite(ctx context.Context, p MyAcceptParams) (AcceptResult, error) {
	if p.Root.UserID <= 0 || p.Root.SID == "" || p.Slug == "" {
		return AcceptResult{}, errors.New("platformstore: accept my invite needs an account, its root session and a team")
	}
	var hashes []string
	if err := s.db.SelectContext(ctx, &hashes, `SELECT i.token_hash
FROM platform_user u
JOIN team_invite i ON i.email = u.email
JOIN team t ON t.id = i.team_id
WHERE u.id = ? AND t.slug = ? AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > ?
  AND t.status IN `+enterableStatuses+`
ORDER BY i.id DESC LIMIT 1`, p.Root.UserID, p.Slug, p.Now.UTC()); err != nil {
		return AcceptResult{}, fmt.Errorf("platformstore: find my invite: %w", err)
	}
	if len(hashes) == 0 {
		return AcceptResult{}, ErrTokenInvalid
	}
	root := p.Root
	h := p.Handoff
	h.ParentSID = root.SID
	return s.AcceptInvite(ctx, AcceptParams{
		TokenHash: hashes[0], Now: p.Now, Root: &root, Handoff: h, Stage: p.Stage, Enable: p.Enable,
	})
}

// reserveRootAccountTx is step 1's account on the root path (AcceptParams.Root), inside the
// transaction that holds the team row, the account FOR UPDATE, its membership row and the invite: it
// must be the root session's account, active, its email (the invite's) verified, and the root session
// live (FOR SHARE, after the account, as CreateTeam takes it; no path locks a session before an
// invite), so a sign-out or a password reset either commits first and refuses the join or waits for
// it. Then the password path's checks.
func reserveRootAccountTx(ctx context.Context, tx *sqlx.Tx, inv Invite, root RootAccept, u User, userErr error) (AcceptResult, error) {
	if userErr != nil {
		if errors.Is(userErr, ErrUserNotFound) {
			return AcceptResult{}, ErrTokenInvalid
		}
		return AcceptResult{}, userErr
	}
	if u.ID != root.UserID || u.Status != UserActive || !u.EmailVerifiedAt.Valid || u.Email.String != inv.Email {
		return AcceptResult{}, ErrTokenInvalid
	}
	var sids []string
	if err := tx.SelectContext(ctx, &sids, `SELECT sid FROM user_session
WHERE sid = ? AND user_id = ? AND aud = 'root' AND revoked_at IS NULL AND created_at > ? FOR SHARE`,
		root.SID, u.ID, root.NotBefore.UTC()); err != nil {
		return AcceptResult{}, fmt.Errorf("platformstore: root session: %w", err)
	}
	if len(sids) != 1 {
		return AcceptResult{}, ErrTokenInvalid
	}
	var active int
	if err := tx.GetContext(ctx, &active, `SELECT COUNT(*) FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active'`, inv.TeamID, u.ID); err != nil {
		return AcceptResult{}, fmt.Errorf("platformstore: read membership: %w", err)
	}
	if active > 0 {
		return AcceptResult{}, ErrAlreadyMember
	}
	if err := teamSetElsewhere(u, inv.TeamID); err != nil {
		return AcceptResult{}, err
	}
	return AcceptResult{UserID: u.ID, Handle: u.Handle}, nil
}
