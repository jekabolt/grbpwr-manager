package platformstore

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
