package platformstore

// SetSweepLockedHook installs f to run in the pending sweep right after it locks a team row, and
// returns the undo. Tests only: it lets a test hold the sweep between its locks.
func SetSweepLockedHook(f func(teamID int64)) (undo func()) {
	old := sweepLockedHook
	sweepLockedHook = f
	return func() { sweepLockedHook = old }
}

// SetVerifyTeamLockedHook installs f immediately after confirmation locks its token's team and
// before it locks the account. Tests only: it makes the team→account order observable.
func SetVerifyTeamLockedHook(f func(teamID int64)) (undo func()) {
	old := verifyTeamLockedHook
	verifyTeamLockedHook = f
	return func() { verifyTeamLockedHook = old }
}

// SetVerifyCodePinnedHook installs f after the unlocked code-token team plan and before the
// transaction. Tests only: it can make a newer letter land on every bounded attempt.
func SetVerifyCodePinnedHook(f func(teamID int64)) (undo func()) {
	old := verifyCodePinnedHook
	verifyCodePinnedHook = f
	return func() { verifyCodePinnedHook = old }
}
