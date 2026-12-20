package platformstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

var (
	ErrLimitedRoot = errors.New("platformstore: full sign-in required")
	ErrEntryLimit  = errors.New("platformstore: workspace entry limit")
)

// WorkspaceEntry opens SID from the signed account session RootSID. Mint reads the
// workspace database and signs under the locks below. It must be safe to repeat on
// a deadlock retry and must not publish the token or re-enter the control plane.
type WorkspaceEntry struct {
	UserID                  int64
	Handle                  string
	RootSID, SID, Slug      string
	Live                    SessionLiveness
	Now                     time.Time
	AccountKey, IPKey       string
	AccountPolicy, IPPolicy AuthAttemptPolicy
	Mint                    func(WorkspaceGrant) (string, error)
}

// WorkspaceGrant is the locked identity, membership and session used to sign.
type WorkspaceGrant struct {
	User User
	Team tenant.Team
	Role string
	Head BridgeHead
	SID  string
}

// EnterWorkspace follows RefreshTeamSession and RevokeRightsSessions:
// team FOR SHARE → account FOR UPDATE → active membership FOR UPDATE →
// root session FOR UPDATE → account and IP budgets → child and session cap.
// The account lock serializes sign-in with sign-out and password changes.
// Removal and deletion wait on the team lock and then see and revoke the child.
func (s *Store) EnterWorkspace(ctx context.Context, p WorkspaceEntry) (MemberTeam, string, error) {
	if p.UserID <= 0 || p.Handle == "" || p.RootSID == "" || p.SID == "" || p.SID == p.RootSID || p.Live.RootNotBefore.IsZero() {
		return MemberTeam{}, "", ErrTokenInvalid
	}
	if p.Mint == nil || p.AccountKey == p.IPKey {
		return MemberTeam{}, "", errors.New("platformstore: incomplete workspace entry")
	}
	now := p.Now.UTC().Truncate(time.Millisecond)
	var member MemberTeam
	var token string
	err := s.inTxFreshRetry(ctx, func(tx *sqlx.Tx) error {
		member, token = MemberTeam{}, ""
		// Directory.BySlug's precedence and redirect window, without the cache.
		// A consistent read filters strangers without waiting on the team's
		// write lock. It grants nothing. Recheck the target and membership
		// under their normal locks. Misses still authenticate and check budgets.
		const target = `COALESCE(
 (SELECT id FROM team WHERE slug = ? AND status <> 'deleted'),
 (SELECT team_id FROM team_slug_history WHERE slug = ? AND redirect_until > UTC_TIMESTAMP(3))
)`
		var candidate int64
		err := tx.GetContext(ctx, &candidate, `SELECT team_id FROM team_member
 WHERE user_id = ? AND status = 'active' AND team_id = `+target, p.UserID, p.Slug, p.Slug)
		if err != nil && !isNoRows(err) {
			return fmt.Errorf("platformstore: entry candidate: %w", err)
		}
		var row teamRow
		if candidate > 0 {
			err = tx.GetContext(ctx, &row, `SELECT `+teamColumns+` FROM team WHERE id = ? FOR SHARE`, candidate)
			if err != nil && !isNoRows(err) {
				return fmt.Errorf("platformstore: entry team: %w", err)
			}
			// READ COMMITTED: the workspace may have been renamed while waiting.
			var matches bool
			if err := tx.GetContext(ctx, &matches, `SELECT COALESCE(? = `+target+`, FALSE)`, candidate, p.Slug, p.Slug); err != nil {
				return fmt.Errorf("platformstore: entry address: %w", err)
			}
			if !matches {
				row = teamRow{}
			}
		}
		team := row.team()
		u, err := lockUserByID(ctx, tx, p.UserID)
		if errors.Is(err, ErrUserNotFound) || (err == nil && (u.Status != UserActive || u.Handle != p.Handle)) {
			return ErrTokenInvalid
		}
		if err != nil {
			return err
		}
		var role string
		err = tx.GetContext(ctx, &role, `SELECT role FROM team_member
WHERE team_id = ? AND user_id = ? AND status = 'active' FOR UPDATE`, team.ID, u.ID)
		if err != nil && !isNoRows(err) {
			return fmt.Errorf("platformstore: entry membership: %w", err)
		}
		head, err := entryRootTx(ctx, tx, u, p.RootSID, p.Live)
		if err != nil {
			return err
		}
		// Once the full account is authenticated, an exhausted budget gives
		// the same answer for every target, even a missing or disabled one.
		// Both reservations roll back on every refusal or failed mint.
		if err := reserveEntryTx(ctx, tx, p.AccountKey, now, p.AccountPolicy); err != nil {
			return err
		}
		if err := reserveEntryTx(ctx, tx, p.IPKey, now, p.IPPolicy); err != nil {
			return err
		}
		// As in awaitingOrNoAccess, only an active member may learn the state.
		switch {
		case team.ID <= 0 || (role != "owner" && role != "member"):
			return ErrNotMember
		case team.Status == tenant.StatusReview:
			return ErrTeamAwaitingApproval
		case team.Status == tenant.StatusProvisioning:
			return ErrTeamNotReady
		case !team.Status.Enterable() || team.DBName == "":
			return ErrNotMember
		}

		member = MemberTeam{TeamID: team.ID, Slug: team.Slug, Name: team.Name, Role: role, Status: row.Status}
		if err := tx.GetContext(ctx, &member.LogoSHA, `SELECT sha256 FROM team_logo WHERE team_id = ?`, team.ID); err != nil && !isNoRows(err) {
			return fmt.Errorf("platformstore: entry logo: %w", err)
		}
		if err := createSessionTx(ctx, tx, p.SID, u.ID, team.ID, SessionTeam, p.RootSID, u.CredGen, now); err != nil {
			return err
		}
		token, err = p.Mint(WorkspaceGrant{User: u, Team: team, Role: role, Head: head, SID: p.SID})
		if err == nil && token == "" {
			return errors.New("platformstore: empty workspace token")
		}
		return err
	})
	if err != nil {
		return MemberTeam{}, "", err
	}
	// Cleanup is opportunistic. A committed mint cannot be turned into a refusal.
	_ = cleanAuthAttempts(ctx, s.db, now)
	return member, token, nil
}

func entryRootTx(ctx context.Context, tx *sqlx.Tx, u User, sid string, live SessionLiveness) (BridgeHead, error) {
	var r struct {
		BridgeHead
		Parent sql.NullString `db:"parent_sid"`
	}
	err := tx.GetContext(ctx, &r, `SELECT aud, created_at, parent_sid FROM user_session
WHERE sid = ? AND user_id = ? AND aud = 'root' AND team_id IS NULL
  AND revoked_at IS NULL AND cred_gen = ? FOR UPDATE`, sid, u.ID, u.CredGen)
	if isNoRows(err) {
		return BridgeHead{}, ErrTokenInvalid
	}
	if err != nil {
		return BridgeHead{}, fmt.Errorf("platformstore: entry root: %w", err)
	}
	if !live.headLive(r.Aud, r.CreatedAt) {
		return BridgeHead{}, ErrTokenInvalid
	}
	if r.Parent.Valid {
		// A dead bridge is unauthenticated. Only a live one gets full_sign_in.
		_, _, ok, err := bridgeChainTx(ctx, tx, sid, u.ID, live)
		if err != nil {
			return BridgeHead{}, err
		}
		if !ok {
			return BridgeHead{}, ErrTokenInvalid
		}
		return BridgeHead{}, ErrLimitedRoot
	}
	return r.BridgeHead, nil
}

func reserveEntryTx(ctx context.Context, tx *sqlx.Tx, key string, now time.Time, policy AuthAttemptPolicy) error {
	if err := validAttempt(key, policy); err != nil {
		return err
	}
	blocked, err := lockAuthAttemptBlockedTx(ctx, tx, key, now)
	if err != nil {
		return err
	}
	if blocked {
		return ErrEntryLimit
	}
	// The reservation reaching the threshold succeeds. Only the next one fails.
	_, err = recordAuthFailureTx(ctx, tx, key, now, policy)
	return err
}
