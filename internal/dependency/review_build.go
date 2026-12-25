package dependency

import "context"

// ReviewBuild verifies a set of merged changes against running builds, never a branch tip.
type ReviewBuild interface {
	Verify(context.Context, string, []string) (string, error)
}
