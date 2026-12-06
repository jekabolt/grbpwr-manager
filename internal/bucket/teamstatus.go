package bucket

import (
	"context"
	"errors"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

const teamStatusReadTimeout = 2 * time.Second

// ErrTeamFilesClosed: the team in ctx may not read its files through a link right now (suspended,
// deleted, not yet confirmed, unknown, or unavailable). See teamFilesReadable.
var ErrTeamFilesClosed = errors.New("bucket: the team's files are closed")

// teamFilesReadable answers whether the ctx team's files may be read through a link this bucket
// hands out or opens: a signed url (PrivateURLNeedle), the file proxy, a presigned pattern,
// library or archive url. Teams mode off and team #1 always pass. Any other team is read directly
// from the control plane on every issuance and passes only while active or provisioning. A ctx without a
// team is left to the ownership checks; a missing lookup, timeout or deleted/suspended/pending/
// review team fails closed.
//
// Out of its reach: a signed url handed out before the delete lives out its window (6 to 12 h), and
// an object written before X13 with public-read answers its bare url until its acl is flipped.
func (b *Bucket) teamFilesReadable(ctx context.Context) bool {
	if b == nil || b.Config == nil || !b.Config.TeamsMode {
		return true
	}
	t, ok := tenant.From(ctx)
	if !ok || t.ID == tenant.TeamOneID {
		return true // no team: the ownership checks (TeamOwnsKey) refuse it on their own
	}
	if b.teamByID == nil {
		return false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, teamStatusReadTimeout)
	defer cancel()
	live, err := b.teamByID(lookupCtx, t.ID)
	if err != nil || live.ID != t.ID {
		return false
	}
	switch live.Status {
	case tenant.StatusActive, tenant.StatusProvisioning:
		return true
	default:
		return false
	}
}

// refuseClosedTeam is teamFilesReadable as an error for the presigners.
func (b *Bucket) refuseClosedTeam(ctx context.Context) error {
	if b.teamFilesReadable(ctx) {
		return nil
	}
	return ErrTeamFilesClosed
}
