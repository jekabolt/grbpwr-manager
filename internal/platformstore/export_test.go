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
