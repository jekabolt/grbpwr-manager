package bucket

import (
	"context"
	"errors"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// ErrTeamFilesClosed: the team in ctx may not read its files through a link right now (deleted,
// not yet confirmed, or a ctx without a status). See teamFilesReadable.
var ErrTeamFilesClosed = errors.New("bucket: the team's files are closed")

// teamFilesReadable answers whether the ctx team's files may be read through a link this bucket
// hands out or opens: a signed url (PrivateURLNeedle), the file proxy, a presigned pattern,
// library or archive url. Teams mode off, team #1 and a ctx without a team (left to the ownership
// checks): always. Any other team only while it is
// active, provisioning or suspended (read-only: its members still sign in and read, and only they
// get links; the public routes refuse a suspended team at the binder). A deleted team (the 30 days
// before the wipe), a pending sign-up, one in review and a ctx without a status get no link and no
// proxy read: the links of a deleted team die with the team, not with the wipe (teams-guard, 06.12).
//
// Out of its reach: a signed url handed out before the delete lives out its window (6 to 12 h), and
// an object written before X13 with public-read answers its bare url until its acl is flipped.
func teamFilesReadable(ctx context.Context, c *Config) bool {
	if c == nil || !c.TeamsMode {
		return true
	}
	t, ok := tenant.From(ctx)
	if !ok || t.ID == tenant.TeamOneID {
		return true // no team: the ownership checks (TeamOwnsKey) refuse it on their own
	}
	switch t.Status {
	case tenant.StatusActive, tenant.StatusProvisioning, tenant.StatusSuspended:
		return true
	default:
		return false
	}
}

// refuseClosedTeam is teamFilesReadable as an error for the presigners.
func (b *Bucket) refuseClosedTeam(ctx context.Context) error {
	if teamFilesReadable(ctx, b.Config) {
		return nil
	}
	return ErrTeamFilesClosed
}
