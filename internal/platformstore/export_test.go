package platformstore

import (
	"context"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jmoiron/sqlx"
)

// SetSweepLockedHook installs f to run in the pending sweep right after it locks a team row, and
// returns the undo. Tests only: it lets a test hold the sweep between its locks.
func (s *Store) SetSweepLockedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.sweepLocked
	s.hooks.sweepLocked = f
	return func() { s.hooks.sweepLocked = old }
}

// SetVerifyTeamLockedHook installs f immediately after confirmation locks its token's team and
// before it locks the account. Tests only: it makes the team→account order observable.
func (s *Store) SetVerifyTeamLockedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.verifyTeamLocked
	s.hooks.verifyTeamLocked = f
	return func() { s.hooks.verifyTeamLocked = old }
}

// SetVerifyCodePinnedHook installs f after the unlocked code-token team plan and before the
// transaction. Tests only: it can make a newer letter land on every bounded attempt.
func (s *Store) SetVerifyCodePinnedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.verifyCodePinned
	s.hooks.verifyCodePinned = f
	return func() { s.hooks.verifyCodePinned = old }
}

// SetAcceptReservedHook installs f between AcceptInvite's reservation and its accept commit, and
// returns the undo. Tests only: it holds one accept there while another runs, or changes the invite.
func (s *Store) SetAcceptReservedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.acceptReserved
	s.hooks.acceptReserved = f
	return func() { s.hooks.acceptReserved = old }
}

// SetJoinReservedHook installs f between a join's reservation (link, code or approved request) and
// its activation commit, and returns the undo. Tests only.
func (s *Store) SetJoinReservedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.joinReserved
	s.hooks.joinReserved = f
	return func() { s.hooks.joinReserved = old }
}

// ResetTeamOneByHandle is ResetTeamOneByAdmin by the team #1 owner by.ActorHandle names (none: the
// first active team #1 owner). Tests only: the old reset's tests name the admin by handle.
func (s *Store) ResetTeamOneByHandle(ctx context.Context, handle, hash string, by TeamOneSet, now time.Time) (CredentialChange, error) {
	var ids []int64
	q := `SELECT m.user_id FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = 1 AND m.role = 'owner' AND m.status = 'active' AND (? = '' OR u.handle = ?) ORDER BY m.user_id LIMIT 1`
	if err := s.db.SelectContext(ctx, &ids, q, by.ActorHandle, by.ActorHandle); err != nil {
		return CredentialChange{}, err
	}
	a := Actor{}
	if len(ids) > 0 {
		a.UserID = ids[0]
	}
	return s.ResetTeamOneByAdmin(ctx, AccountGuard{TeamID: tenant.TeamOneID, Handle: handle, Actor: a}, hash, by, now)
}

// Mirror is a fixed confirmed-owner answer for MemberChangeParams.MirrorOwners in tests.
func Mirror(ids ...int64) func(context.Context) ([]int64, error) {
	return func(context.Context) ([]int64, error) { return ids, nil }
}

// SetMemberRowsLockedHook installs f right after a member password action locks the two member rows
// of its team, before it reads the account's other teams. Tests only: it lines two crossing actions
// up so they meet in a deadlock.
func (s *Store) SetMemberRowsLockedHook(f func(teamID int64)) (undo func()) {
	old := s.hooks.memberRowsLocked
	s.hooks.memberRowsLocked = f
	return func() { s.hooks.memberRowsLocked = old }
}

// DeadlockVictims is how many transactions of this store were run again as a deadlock victim.
func (s *Store) DeadlockVictims() int64 { return s.deadlockVictims.Load() }

// Handle allocation (insertUserTx) for the external tests.
const (
	MaxHandleTriesForTest = maxHandleTries
	HandleMaxLenForTest   = handleMaxLen
)

// InsertUserForTest creates an active account with the handle base (derived, or fixed) and returns
// the handle it got.
func InsertUserForTest(ctx context.Context, s *Store, email, base string, fixed bool, now time.Time) (string, error) {
	var got string
	err := s.inTx(ctx, func(tx *sqlx.Tx) error {
		_, h, err := insertUserTx(ctx, tx, email, "h", UserActive, nil, false, base, fixed, "", "", "", now)
		got = h
		return err
	})
	return got, err
}
