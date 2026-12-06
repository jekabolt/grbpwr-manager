package platformstore

// SetSweepLockedHook installs f to run in the pending sweep right after it locks a team row, and
// returns the undo. Tests only: it lets a test hold the sweep between its locks.
func SetSweepLockedHook(f func(teamID int64)) (undo func()) {
	old := sweepLockedHook
	sweepLockedHook = f
	return func() { sweepLockedHook = old }
}
