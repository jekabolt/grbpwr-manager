package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
)

// Invite is a live team_invite as its link shows it.
type Invite struct {
	ID          int64     `db:"id"`
	TeamID      int64     `db:"team_id"`
	TeamSlug    string    `db:"slug"`
	TeamName    string    `db:"name"`
	TeamStatus  string    `db:"status"`
	Email       string    `db:"email"`
	Role        string    `db:"role"`
	Permissions []byte    `db:"permissions"` // JSON [{"section":"…","access":"read|write"}]
	InvitedBy   int64     `db:"invited_by"`
	ExpiresAt   time.Time `db:"expires_at"`
	// Name is the person's name as the inviter typed it ("" = none); it seeds a new account's
	// first and last name on accept.
	Name string `db:"invite_name"`
	// AccountExists: the invited email already has a verified account (the join form then asks only
	// for its password, no handle).
	AccountExists bool `db:"-"`
}

// enterableStatuses is tenant.Status.Enterable's set as SQL: the statuses a person may enter a team
// in now. Every public read that names a team (its card, a provider start on its address, an invite,
// a join link) shows only these; TestEnterableAtAddressIsTheHandoffSet pins it to Enterable.
const enterableStatuses = `('active', 'suspended')`

const inviteSelect = `SELECT i.id, i.team_id, t.slug, t.name, t.status, i.email, i.role, i.permissions, i.invited_by, i.expires_at,
i.name AS invite_name
FROM team_invite i JOIN team t ON t.id = i.team_id
WHERE i.token_hash = ? AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > ? AND t.status IN ` + enterableStatuses

// InviteByToken returns the live invite with this token hash (ErrTokenInvalid when there is none).
// Only a team a person may enter now has a live invite (enterableStatuses): one pending, awaiting
// review or being set up answers as a dead link, its name not shown.
func (s *Store) InviteByToken(ctx context.Context, tokenHash string, now time.Time) (Invite, error) {
	var inv Invite
	if err := s.db.GetContext(ctx, &inv, inviteSelect, tokenHash, now); err != nil {
		if isNoRows(err) {
			return Invite{}, ErrTokenInvalid
		}
		return Invite{}, fmt.Errorf("platformstore: read invite: %w", err)
	}
	var emails []string
	if err := s.db.SelectContext(ctx, &emails, `SELECT email FROM platform_user WHERE email = ? AND status <> 'pending'`, inv.Email); err != nil {
		return Invite{}, fmt.Errorf("platformstore: invite account: %w", err)
	}
	for _, email := range emails {
		if email == inv.Email {
			inv.AccountExists = true
			break
		}
	}
	return inv, nil
}

// AcceptParams is one join-form submission. The caller validated the handle and hashed the password.
type AcceptParams struct {
	TokenHash string
	Now       time.Time
	// PasswordMatches checks the typed password against an existing active account's hash.
	PasswordMatches func(hash string) bool
	// NewPasswordHash is the typed password hashed, for a new or still-pending account.
	NewPasswordHash string
	// Handle is the chosen handle for a new account ("" = derive from HandleBase).
	Handle, HandleBase string
	Handoff            NewToken
	// Stage writes the member's admins row in the team's database DISABLED, with the invite's
	// rights. It runs inside the commit that consumes the invite, while that commit holds the live
	// invite and the 'joining' membership: only the access the invite carries at that moment is ever
	// staged, and an accept that comes late (its invite consumed, revoked or resent, its membership
	// already active or removed) stages nothing. A failure rolls that commit back: the membership
	// stays reserved, the row unusable, the invite live. team is resolved before the transaction, so
	// the hook needs no control-plane connection of its own while it holds one.
	Stage func(ctx context.Context, team tenant.Team, inv Invite, handle string) error
	// Enable finishes the staged row once the membership is active (the join's last step): it
	// re-reads the membership and enables the row only through the team-side compare-and-set.
	// false = not enabled (the member was removed or the row re-decided meanwhile).
	Enable func(ctx context.Context, inv Invite, userID int64, handle string) (bool, error)
	// TermsVersion is the terms version accepted on the join page ("" = not accepted). Required
	// only when the invite creates a new account; an existing one is never asked again.
	TermsVersion string
	// FirstName and LastName name a new account, or a pending one that has no name yet ("" = none);
	// an existing active account keeps its own. The caller split them from the join form's name, or
	// from the invite's when the form had none.
	FirstName, LastName string

	// Provider, when set, accepts the invite with a verified provider sign-in instead of a password
	// (teams O §2, lane O3): the provider must vouch for the invited email (verified, authoritative,
	// ProviderEmail equal to it) and its identity, when already known, must be that account's,
	// otherwise ErrInviteMismatch. An existing active account joins with its password untouched and
	// the identity linked; a pending one is claimed as a provider sign-in claims it, in the commit
	// that consumes the invite (step 3), with the identity linked there too; no account → a new one
	// as a provider sign-up creates it (unusable password), terms still required. An
	// operator's account → ErrProviderOperator, a disabled one → ErrProviderDisabled. Handoff is
	// then inserted as a sign-in code for the invite's team (its exchange answers enter_team_slug).
	// PasswordMatches and NewPasswordHash are not used.
	Provider *ProviderSignIn
	// ProviderEmail is Provider.Email normalised by the caller ("" when it is not a usable address).
	ProviderEmail string
	// UnusableHash makes the password hash of an account the provider path creates or claims.
	UnusableHash func() (string, error)

	// Root, when set, accepts the invite with a root session instead of the password (AcceptMyInvite):
	// the invited account must be Root's, active, its email verified, the session live
	// (reserveRootAccountTx). A pending or missing account is refused (ErrTokenInvalid): there is
	// nothing to create or claim. Not with Provider.
	Root *RootAccept
}

// ErrInviteMismatch: a provider sign-in accepting an invite does not vouch for the invited email,
// or its identity already belongs to another account. Key invite_mismatch.
var ErrInviteMismatch = errors.New("platformstore: provider identity does not match the invite")

// AcceptResult is an accepted invite: who joined which team, and whether the account is new.
type AcceptResult struct {
	UserID   int64
	Handle   string
	TeamID   int64
	TeamSlug string
	Created  bool
	// EnablePending: the last step failed or found nothing to enable; a row still staged is
	// finished on the member's next platform sign-in to the team.
	EnablePending bool
	// SIDs are sessions a provider claim of a pending account revoked (the caller drops them from
	// the edge cache).
	SIDs []string
}

// AcceptInvite consumes an invite in three steps, so the team's admins row is never usable while
// the control plane has not made the member active:
//
//  1. reserve (one commit): the account (existing → its password must match; pending → left as it
//     is, claimed in step 2; none → created with the chosen handle, email counted verified) and a
//     'joining' membership (sign-in and hand-off read only 'active'); an invite for a person who is
//     already an active member is refused (ErrAlreadyMember) and changes nothing;
//  2. accept (one commit): the team, the invite and the reservation are locked again, and under
//     those locks the member's admins row is staged DISABLED with the invite's rights as locked
//     there, with the team-side join_pending marker (Stage); a pending account is claimed (activated
//     with the new password, or made a provider account with the identity linked; what its sign-up
//     left waiting dropped) in the same commit, so a join that fails before it leaves the sign-up
//     whole; the membership becomes active, the invite consumed, the hand-off inserted;
//  3. Enable re-reads the membership and enables the row through the team-side compare-and-set.
//
// An owner's change of the invite's access (SetInviteAccess) either commits before step 2 locks the
// invite (and is what step 2 stages) or waits and finds it consumed: the member never joins with
// access the owner replaced. Two accepts of one link are one join: the second waits for the first
// commit and finds the invite spent, so it never writes the row. The marker lives in the team
// database, so enabling and clearing it are one write, and any disable of the row clears it: a late
// finish never re-enables a row someone disabled. A failure or crash in step 2 leaves the membership
// reserved and the invite live (the same link runs again; an expired one is swept by SweepJoining,
// a staged row stays disabled). A crash after step 2 leaves the marker on an active member's row:
// their next platform sign-in to the team finishes it.
// ErrTeamReadOnly for a suspended team, ErrWrongPassword, ErrHandleTaken, ErrTermsRequired,
// ErrAlreadyMember, else ErrTokenInvalid; on the provider path (p.Provider) also ErrInviteMismatch,
// ErrProviderOperator, ErrProviderDisabled.
func (s *Store) AcceptInvite(ctx context.Context, p AcceptParams) (AcceptResult, error) {
	if p.Root != nil && p.Provider != nil {
		return AcceptResult{}, errors.New("platformstore: an invite is accepted with a root session or a provider, not both")
	}
	if p.Provider != nil {
		in := *p.Provider
		in.Subject = strings.TrimSpace(in.Subject)
		if (in.Provider != ProviderGoogle && in.Provider != ProviderApple) || in.Subject == "" || len(in.Subject) > 255 ||
			p.UnusableHash == nil {
			return AcceptResult{}, errors.New("platformstore: provider invite needs a provider, a subject and a hash maker")
		}
		p.Provider = &in
	}
	res, reserved, claim, err := s.reserveInvite(ctx, p)
	if err != nil {
		return AcceptResult{}, err
	}
	if s.hooks.acceptReserved != nil {
		s.hooks.acceptReserved(reserved.TeamID)
	}
	// Resolved before step 2's transaction: the staging inside it must not wait for a second
	// control-plane connection (a small pool) while it holds one.
	var team tenant.Team
	if p.Stage != nil {
		if team, err = s.dir.ByID(ctx, reserved.TeamID); err != nil {
			if errors.Is(err, tenant.ErrNotFound) {
				return AcceptResult{}, ErrTokenInvalid
			}
			return AcceptResult{}, fmt.Errorf("platformstore: invite team: %w", err)
		}
	}
	sids, inv, err := s.activateInvite(ctx, p, reserved, team, res, claim)
	if err != nil {
		return AcceptResult{}, err
	}
	res.TeamID, res.TeamSlug, res.SIDs = inv.TeamID, inv.TeamSlug, sids
	if p.Enable != nil {
		if ok, err := p.Enable(ctx, inv, res.UserID, res.Handle); err != nil || !ok {
			res.EnablePending = true
		}
	}
	return res, nil
}

// SweepJoining removes reserved memberships whose invite is no longer live (expired, revoked or
// gone): the join can never finish, and the staged admins row stays disabled. It returns how many.
//
// Both statements may meet a join or an accept in the other lock order (the plan of a multi-table
// DELETE is MySQL's), so each is retried as a deadlock victim; each is one statement, nothing
// outside it.
func (s *Store) SweepJoining(ctx context.Context, now time.Time) (int64, error) {
	if err := s.retryDeadlock(func() error {
		_, err := s.db.ExecContext(ctx, `UPDATE team_join_request SET status = 'expired', decided_at = ?
WHERE status = 'pending' AND created_at <= ?`, now, now.Add(-joinRequestLifetime))
		return err
	}); err != nil {
		return 0, fmt.Errorf("platformstore: expire join requests: %w", err)
	}
	var r sql.Result
	err := s.retryDeadlock(func() error {
		var err error
		r, err = s.db.ExecContext(ctx, `DELETE m FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.status = 'joining' AND NOT EXISTS (
  SELECT 1 FROM team_invite i
  WHERE i.team_id = m.team_id AND i.email = u.email AND i.accepted_at IS NULL AND i.revoked_at IS NULL AND i.expires_at > ?)
AND NOT EXISTS (
  SELECT 1 FROM team_join_request r
  WHERE r.team_id = m.team_id AND r.user_id = m.user_id AND r.status = 'approved')`, now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("platformstore: sweep joining: %w", err)
	}
	return r.RowsAffected()
}

// lockLiveInviteTx locks the team row FOR SHARE, then the live invite of tokenHash (lock order at
// DeleteTeam), and checks that the invite belongs to teamID and its team takes members. A delete
// either commits first (the invite is revoked, the team deleted: refused) or waits for this commit.
// lockMembershipTx locks the person's membership row of the team (or its gap when there is none)
// before the invite: the joins hold the account, then the membership row, then ask for the team's
// live invites (decideJoinTx, activateJoinReservation), so an accept takes them in that order too.
func lockMembershipTx(ctx context.Context, tx *sqlx.Tx, teamID, userID int64) error {
	var sts []string
	if err := tx.SelectContext(ctx, &sts, `SELECT status FROM team_member WHERE team_id = ? AND user_id = ? FOR UPDATE`,
		teamID, userID); err != nil {
		return fmt.Errorf("platformstore: lock membership: %w", err)
	}
	return nil
}

func lockLiveInviteTx(ctx context.Context, tx *sqlx.Tx, teamID int64, tokenHash string, now time.Time) (Invite, error) {
	st, err := shareTeamTx(ctx, tx, teamID)
	if err != nil {
		return Invite{}, err
	}
	var inv Invite
	if err := tx.GetContext(ctx, &inv, inviteSelect+` FOR UPDATE OF i`, tokenHash, now); err != nil {
		if isNoRows(err) {
			return Invite{}, ErrTokenInvalid
		}
		return Invite{}, fmt.Errorf("platformstore: lock invite: %w", err)
	}
	if inv.TeamID != teamID {
		return Invite{}, ErrTokenInvalid
	}
	inv.TeamStatus = st // as locked above
	switch st {
	case "active":
		return inv, nil
	case "suspended":
		return Invite{}, ErrTeamReadOnly
	default:
		return Invite{}, ErrTokenInvalid
	}
}

// inviteTeam reads, outside any transaction, which team the invite of tokenHash belongs to, so
// the accept can lock the team row before the invite. ErrTokenInvalid when there is none.
func (s *Store) inviteTeam(ctx context.Context, tokenHash string) (int64, string, error) {
	var row struct {
		TeamID int64  `db:"team_id"`
		Email  string `db:"email"`
	}
	if err := s.db.GetContext(ctx, &row, `SELECT team_id, email FROM team_invite WHERE token_hash = ?`, tokenHash); err != nil {
		if isNoRows(err) {
			return 0, "", ErrTokenInvalid
		}
		return 0, "", fmt.Errorf("platformstore: find invite: %w", err)
	}
	return row.TeamID, row.Email, nil
}

// reserveInvite is step 1 of AcceptInvite. claim: the account is a pending sign-up, to be claimed
// by step 3 (on both paths: nothing of the sign-up is touched before the invite is consumed).
func (s *Store) reserveInvite(ctx context.Context, p AcceptParams) (AcceptResult, Invite, bool, error) {
	teamID, inviteEmail, err := s.inviteTeam(ctx, p.TokenHash)
	if err != nil {
		return AcceptResult{}, Invite{}, false, err
	}
	var (
		res   AcceptResult
		inv   Invite
		claim bool
	)
	// Lock order team → account → membership → invite, the joins' (JoinTeam holds the account and
	// its membership and asks for this team's live invites): the account is found by the invite's
	// address read above, and the invite, locked after it, must still be that address's.
	err = s.retryDeadlock(func() error {
		return s.withPendingAccountTeamLocks(ctx, inviteEmail,
			func(context.Context) ([]int64, error) { return []int64{teamID}, nil }, nil,
			func(tx *sqlx.Tx, u User, userErr error) error {
				res, claim, inv = AcceptResult{}, false, Invite{}
				if userErr == nil {
					if err := lockMembershipTx(ctx, tx, teamID, u.ID); err != nil {
						return err
					}
				}
				var err error
				if inv, err = lockLiveInviteTx(ctx, tx, teamID, p.TokenHash, p.Now); err != nil {
					return err
				}
				if inv.Email != inviteEmail {
					return ErrTokenInvalid
				}
				if p.Root != nil {
					if res, err = reserveRootAccountTx(ctx, tx, inv, *p.Root, u, userErr); err != nil {
						return err
					}
					return reserveMembershipTx(ctx, tx, inv, res.UserID, p.Now)
				}
				if p.Provider != nil {
					if res, claim, err = reserveProviderAccountTx(ctx, tx, inv, p, u, userErr); err != nil {
						return err
					}
					return reserveMembershipTx(ctx, tx, inv, res.UserID, p.Now)
				}
				switch {
				case errors.Is(userErr, ErrUserNotFound):
					if p.TermsVersion == "" {
						return ErrTermsRequired
					}
					verified := p.Now
					handle, fixed := p.Handle, true
					if handle == "" {
						handle, fixed = p.HandleBase, false
					}
					id, h, err := insertUserTx(ctx, tx, inv.Email, p.NewPasswordHash, UserActive, &verified, false, handle, fixed, p.TermsVersion,
						p.FirstName, p.LastName, p.Now)
					if err != nil {
						return err
					}
					res.UserID, res.Handle, res.Created = id, h, true
				case userErr != nil:
					return userErr
				case u.Status == UserActive:
					if p.PasswordMatches == nil || !p.PasswordMatches(u.PasswordHash) {
						return ErrWrongPassword
					}
					// After the password: the membership state is not told to someone who only holds the link.
					var active int
					if err := tx.GetContext(ctx, &active, `SELECT COUNT(*) FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active'`, inv.TeamID, u.ID); err != nil {
						return fmt.Errorf("platformstore: read membership: %w", err)
					}
					if active > 0 {
						return ErrAlreadyMember
					}
					if err := teamSetElsewhere(u, inv.TeamID); err != nil {
						return err
					}
					res.UserID, res.Handle = u.ID, u.Handle
				case u.Status == UserPending:
					// Claimed in step 3, in the commit that consumes the invite (claimInvitedPendingTx): a
					// join that fails before it leaves the sign-up as it was.
					res.UserID, res.Handle, claim = u.ID, u.Handle, true
				case u.Status == UserDeleted:
					// After the password, as for an active account: only its holder learns it is deleted.
					if p.PasswordMatches == nil || !p.PasswordMatches(u.PasswordHash) {
						return ErrWrongPassword
					}
					return deletedAccountErr(u, p.Now)
				default:
					return ErrTokenInvalid
				}
				return reserveMembershipTx(ctx, tx, inv, res.UserID, p.Now)
			})
	})
	return res, inv, claim, err
}

// reserveMembershipTx is step 1's 'joining' membership (an active one stays active).
func reserveMembershipTx(ctx context.Context, tx *sqlx.Tx, inv Invite, userID int64, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO team_member (team_id, user_id, role, status, created_at)
VALUES (?, ?, ?, 'joining', ?) ON DUPLICATE KEY UPDATE status = IF(status = 'active', 'active', 'joining')`,
		inv.TeamID, userID, inv.Role, now); err != nil {
		return fmt.Errorf("platformstore: reserve membership: %w", err)
	}
	return nil
}

// reserveProviderAccountTx is step 1's account on the provider path (AcceptParams.Provider), inside
// the transaction that holds the team row and the invite. The provider's word on the email is
// checked before any lookup; the identity is read without a lock (its unique key settles a
// concurrent link), the invited account FOR UPDATE (lock order: team, account, its identities).
// claim: the account is a pending sign-up; it is left as it is (the identity not linked) and claimed
// by step 3, in the commit that consumes the invite (claimInvitedProviderTx).
func reserveProviderAccountTx(ctx context.Context, tx *sqlx.Tx, inv Invite, p AcceptParams,
	u User, userErr error) (AcceptResult, bool, error) {
	in := *p.Provider
	if p.ProviderEmail == "" || p.ProviderEmail != inv.Email || !in.EmailVerified || !in.EmailAuthoritative {
		return AcceptResult{}, false, ErrInviteMismatch
	}
	known, err := knownIdentityTx(ctx, tx, in)
	if err != nil {
		return AcceptResult{}, false, err
	}
	var res AcceptResult
	switch {
	case errors.Is(userErr, ErrUserNotFound):
		if len(known) > 0 {
			return AcceptResult{}, false, ErrInviteMismatch // the identity is another account's
		}
		if p.TermsVersion == "" {
			return AcceptResult{}, false, ErrTermsRequired
		}
		hash, herr := p.UnusableHash()
		if herr != nil {
			return AcceptResult{}, false, herr
		}
		verified := p.Now
		id, h, err := insertUserTx(ctx, tx, inv.Email, hash, UserActive, &verified, false, p.HandleBase, false, p.TermsVersion,
			p.FirstName, p.LastName, p.Now)
		if errors.Is(err, ErrTokenInvalid) {
			return AcceptResult{}, false, errIdentityRace // the same email was created a moment ago
		}
		if err != nil {
			return AcceptResult{}, false, err
		}
		res = AcceptResult{UserID: id, Handle: h, Created: true}
	case userErr != nil:
		return AcceptResult{}, false, userErr
	case len(known) > 0 && known[0] != u.ID:
		return AcceptResult{}, false, ErrInviteMismatch
	case u.IsOperator:
		return AcceptResult{}, false, ErrProviderOperator
	case u.Status == UserDisabled:
		return AcceptResult{}, false, ErrProviderDisabled
	case u.Status == UserDeleted:
		return AcceptResult{}, false, deletedAccountErr(u, p.Now)
	case u.Status == UserActive:
		var active int
		if err := tx.GetContext(ctx, &active, `SELECT COUNT(*) FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active'`, inv.TeamID, u.ID); err != nil {
			return AcceptResult{}, false, fmt.Errorf("platformstore: read membership: %w", err)
		}
		if active > 0 {
			return AcceptResult{}, false, ErrAlreadyMember
		}
		if err := teamSetElsewhere(u, inv.TeamID); err != nil {
			return AcceptResult{}, false, err
		}
		res = AcceptResult{UserID: u.ID, Handle: u.Handle}
	case u.Status == UserPending:
		// The pre-hijack claim waits for step 3: a join that fails before it (the team admins row,
		// the invite revoked or resent between the steps) leaves the sign-up whole and the identity
		// unlinked.
		return AcceptResult{UserID: u.ID, Handle: u.Handle}, true, nil
	default:
		return AcceptResult{}, false, ErrTokenInvalid
	}
	if err := linkIdentityTx(ctx, tx, res.UserID, in, len(known) > 0, p.Now); err != nil {
		return AcceptResult{}, false, err
	}
	return res, false, nil
}

// knownIdentityTx reads which account holds the provider identity, without a lock (its unique key
// settles a concurrent link).
func knownIdentityTx(ctx context.Context, tx *sqlx.Tx, in ProviderSignIn) ([]int64, error) {
	var known []int64
	if err := tx.SelectContext(ctx, &known, `SELECT user_id FROM platform_identity WHERE provider = ? AND subject = ?`,
		in.Provider, in.Subject); err != nil {
		return nil, fmt.Errorf("platformstore: find identity: %w", err)
	}
	return known, nil
}

// linkIdentityTx links the provider identity to the account (known: it already is, and its last
// sign-in is stamped).
func linkIdentityTx(ctx context.Context, tx *sqlx.Tx, userID int64, in ProviderSignIn, known bool, now time.Time) error {
	if known {
		if _, err := tx.ExecContext(ctx, `UPDATE platform_identity SET last_login_at = ? WHERE provider = ? AND subject = ? AND user_id = ?`,
			now, in.Provider, in.Subject, userID); err != nil {
			return fmt.Errorf("platformstore: stamp identity: %w", err)
		}
		return nil
	}
	return insertIdentityTx(ctx, tx, userID, in, now)
}

// claimInvitedProviderTx is step 3's account on the provider path when step 1 found a pending
// sign-up, under the same locks as step 1 (its pending teams, the team, the invite, the account
// FOR UPDATE). The provider's word is the one step 1 checked (the same verified sign-in of this
// call, never presented again); its identity is read again, since a link may have given it to
// another account between the steps (ErrInviteMismatch). A sign-up still pending gets the
// pre-hijack claim, as a provider sign-in makes it: whoever typed its password loses it, and its
// pending teams, join intent and letters go. One confirmed or claimed between the steps is checked
// as step 1 checks an active account. The identity is linked in this commit either way. Returns the
// sessions the claim revoked and the team ids it deleted.
func claimInvitedProviderTx(ctx context.Context, tx *sqlx.Tx, p AcceptParams, u User) ([]string, []int64, error) {
	in := *p.Provider
	known, err := knownIdentityTx(ctx, tx, in)
	if err != nil {
		return nil, nil, err
	}
	var (
		sids  []string
		teams []int64
	)
	switch {
	case len(known) > 0 && known[0] != u.ID:
		return nil, nil, ErrInviteMismatch
	case u.IsOperator:
		return nil, nil, ErrProviderOperator
	case u.Status == UserDisabled:
		return nil, nil, ErrProviderDisabled
	case u.Status == UserDeleted:
		return nil, nil, deletedAccountErr(u, p.Now)
	case u.Status == UserPending:
		if sids, teams, err = claimPendingTx(ctx, tx, u.ID, ProviderParams{Now: p.Now, UnusableHash: p.UnusableHash}); err != nil {
			return nil, nil, err
		}
		if err := setNamesIfEmptyTx(ctx, tx, u.ID, p.FirstName, p.LastName); err != nil {
			return nil, nil, err
		}
	case u.Status == UserActive:
	default:
		return nil, nil, ErrTokenInvalid
	}
	if err := linkIdentityTx(ctx, tx, u.ID, in, len(known) > 0, p.Now); err != nil {
		return nil, nil, err
	}
	return sids, teams, nil
}

// activateInvite is step 2 of AcceptInvite: the team and the invite are re-checked under lock, the
// row staged with the invite as locked, the invite consumed. claim: the account was a pending sign-up
// at step 1; it is claimed here, in the commit that consumes the invite, under the same locks as step
// 1 (its pending teams, the team, the invite, the account). Returns the sessions a provider claim
// revoked and the invite as locked (what was staged and consumed).
func (s *Store) activateInvite(ctx context.Context, p AcceptParams, reserved Invite, team tenant.Team,
	res AcceptResult, claim bool) ([]string, Invite, error) {
	userID := res.UserID
	stage := func(inv Invite) error {
		if p.Stage == nil {
			return nil
		}
		if err := p.Stage(ctx, team, inv, res.Handle); err != nil {
			return fmt.Errorf("platformstore: team admins row: %w", err)
		}
		return nil
	}
	if claim {
		var (
			inv   Invite
			swept []int64
			sids  []string
		)
		// team → account → membership → invite, as in step 1.
		err := s.retryDeadlock(func() error {
			return s.withPendingAccountTeamLocks(ctx, reserved.Email,
				func(context.Context) ([]int64, error) { return []int64{reserved.TeamID}, nil }, nil,
				func(tx *sqlx.Tx, u User, userErr error) error {
					swept, sids, inv = nil, nil, Invite{}
					if userErr == nil {
						if err := lockMembershipTx(ctx, tx, reserved.TeamID, u.ID); err != nil {
							return err
						}
					}
					var err error
					if inv, err = lockLiveInviteTx(ctx, tx, reserved.TeamID, p.TokenHash, p.Now); err != nil {
						return err
					}
					if inv.ID != reserved.ID {
						return ErrTokenInvalid
					}
					switch {
					case errors.Is(userErr, ErrUserNotFound):
						return ErrTokenInvalid // swept or replaced between the steps
					case userErr != nil:
						return userErr
					case u.ID != userID:
						return ErrTokenInvalid
					case p.Provider != nil:
						var err error
						if sids, swept, err = claimInvitedProviderTx(ctx, tx, p, u); err != nil {
							return err
						}
					case u.Status == UserDeleted:
						// As in step 1: only the holder of the password learns the account is deleted.
						if p.PasswordMatches == nil || !p.PasswordMatches(u.PasswordHash) {
							return ErrWrongPassword
						}
						return deletedAccountErr(u, p.Now)
					case u.Status == UserPending:
						gone, err := claimInvitedPendingTx(ctx, tx, u.ID, p)
						if err != nil {
							return err
						}
						swept = gone
					case u.Status == UserActive:
						// The sign-up was confirmed (or claimed) between the steps: the account now has a
						// password the person accepting did not prove.
						if p.PasswordMatches == nil || !p.PasswordMatches(u.PasswordHash) {
							return ErrWrongPassword
						}
					default:
						return ErrTokenInvalid
					}
					return finishInviteTx(ctx, tx, p, inv, userID, stage)
				})
		})
		for _, id := range swept {
			s.dir.Invalidate(id)
		}
		if err != nil {
			return nil, inv, err
		}
		return sids, inv, nil
	}
	var inv Invite
	err := s.inTxRetry(ctx, func(tx *sqlx.Tx) error {
		inv = Invite{}
		// team → account → membership → invite, as in step 1. The account again, FOR SHARE: a delete
		// that committed after step 1 left the reservation 'joining', and it must not turn active for
		// a deleted account; a delete that comes later waits for this commit and freezes the
		// membership it finds active. The invite's refusals keep their place before the account's.
		if _, err := shareTeamTx(ctx, tx, reserved.TeamID); err != nil {
			return err
		}
		u, uerr := shareUserByID(ctx, tx, userID)
		if uerr != nil && !errors.Is(uerr, ErrUserNotFound) {
			return uerr
		}
		if err := lockMembershipTx(ctx, tx, reserved.TeamID, userID); err != nil {
			return err
		}
		var err error
		inv, err = lockLiveInviteTx(ctx, tx, reserved.TeamID, p.TokenHash, p.Now)
		if err != nil {
			return err
		}
		if inv.ID != reserved.ID {
			return ErrTokenInvalid
		}
		if uerr != nil {
			return ErrTokenInvalid
		}
		if u.Status == UserDeleted {
			return deletedAccountErr(u, p.Now)
		}
		if u.Status != UserActive {
			return ErrTokenInvalid
		}
		return finishInviteTx(ctx, tx, p, inv, userID, stage)
	})
	return nil, inv, err
}

// claimInvitedPendingTx: the invite proves the inbox, so the half-finished sign-up becomes a verified
// account with the password typed at accept. Whoever typed the sign-up's password loses it, and with
// it what that sign-up left waiting (as a provider claim and a repeated sign-up do): its pending teams
// (locked by withPendingAccountTeamLocks), its join intent and its confirm and reset letters. Returns
// the team ids deleted.
func claimInvitedPendingTx(ctx context.Context, tx *sqlx.Tx, userID int64, p AcceptParams) ([]int64, error) {
	gone, err := deletePendingTeamsTx(ctx, tx, `created_by = ? AND status = 'pending'`, userID)
	if err != nil {
		return nil, fmt.Errorf("platformstore: drop pending teams of invited user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM platform_join_intent WHERE user_id = ?`, userID); err != nil {
		return nil, fmt.Errorf("platformstore: clear join intent of invited user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE email_token SET used_at = ?
WHERE user_id = ? AND purpose IN ('verify', 'verify_join', 'reset') AND used_at IS NULL`, p.Now, userID); err != nil {
		return nil, fmt.Errorf("platformstore: expire letters of invited user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE platform_user SET password_hash = ?, status = 'active',
email_verified_at = COALESCE(email_verified_at, ?) WHERE id = ?`, p.NewPasswordHash, p.Now, userID); err != nil {
		return nil, fmt.Errorf("platformstore: activate invited user: %w", err)
	}
	if err := setNamesIfEmptyTx(ctx, tx, userID, p.FirstName, p.LastName); err != nil {
		return nil, err
	}
	return gone, nil
}

// finishInviteTx is the rest of step 2, once the invite and the account are checked under lock: the
// reservation is locked, the row staged (stage), the membership turns active, the invite is consumed,
// the hand-off inserted.
func finishInviteTx(ctx context.Context, tx *sqlx.Tx, p AcceptParams, inv Invite, userID int64, stage func(Invite) error) error {
	var prev string
	if err := tx.GetContext(ctx, &prev, `SELECT status FROM team_member WHERE team_id = ? AND user_id = ? FOR UPDATE`,
		inv.TeamID, userID); err != nil {
		if isNoRows(err) {
			return ErrTokenInvalid // swept between the steps
		}
		return fmt.Errorf("platformstore: lock membership: %w", err)
	}
	switch prev {
	case "joining":
	case "active":
		// Joined meanwhile another way (a request, another link): this accept changes nothing about
		// the person's access, neither the row nor the role.
		return ErrAlreadyMember
	default:
		return ErrTokenInvalid // removed (or frozen) between the steps: stays out
	}
	// Under the invite's lock and the reservation's: no other accept, change of the invite's access,
	// removal or second staging can come between this write and the commit that consumes the invite.
	if err := stage(inv); err != nil {
		return err
	}
	// A membership coming back (joining → active) starts clean: every older session of the person
	// in this team is revoked, so nothing from before a removal comes back to life with it. A
	// membership that starts owes the first entry (P0 §4).
	if _, err := revokeTeamSessionsTx(ctx, tx, userID, inv.TeamID, p.Now, false); err != nil {
		return err
	}
	r, err := tx.ExecContext(ctx, `UPDATE team_member SET role = ?, entry_pending = 1, status = 'active'
WHERE team_id = ? AND user_id = ? AND status = 'joining'`, inv.Role, inv.TeamID, userID)
	if err != nil {
		return fmt.Errorf("platformstore: activate membership: %w", err)
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return ErrTokenInvalid
	}
	r, err = tx.ExecContext(ctx, `UPDATE team_invite SET accepted_at = ? WHERE id = ? AND accepted_at IS NULL`, p.Now, inv.ID)
	if err != nil {
		return fmt.Errorf("platformstore: accept invite: %w", err)
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return ErrTokenInvalid
	}
	if err := closePendingJoinRequestsTx(ctx, tx, inv.TeamID, userID, p.Now); err != nil {
		return err
	}
	h := p.Handoff
	h.Purpose, h.TeamID = "handoff", inv.TeamID // h.CodeHash: the accepting browser's challenge
	if p.Provider != nil {
		// The provider path lands on the root page: a sign-in code that names the team.
		h.Purpose, h.CodeHash, h.ParentSID = "signin", "", ""
	}
	return insertTokenTx(ctx, tx, userID, h, p.Now)
}
