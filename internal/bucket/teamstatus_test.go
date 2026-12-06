package bucket

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/require"
)

// Every issuance uses the live control-plane status, not the status captured in ctx. Deleted,
// suspended, pending and review teams get no link to their own files; active and provisioning do.
func TestClosedTeamGetsNoFileLinks(t *testing.T) {
	closed := []tenant.Status{tenant.StatusDeleted, tenant.StatusSuspended, tenant.StatusPending, tenant.StatusReview, ""}
	open := []tenant.Status{tenant.StatusActive, tenant.StatusProvisioning}
	setLive := func(b *Bucket, st tenant.Status) {
		b.UseTeamLookup(func(ctx context.Context, id int64) (tenant.Team, error) {
			_, ok := ctx.Deadline()
			require.True(t, ok, "control-plane read has a short deadline")
			return tenant.Team{ID: id, Status: st}, nil
		})
	}

	t.Run("signed urls", func(t *testing.T) {
		b := newSignBucket(t, nil)
		own := teamFileURL(fileKeyA, "a-og.webp")
		text := `{"img":"` + own + `"}`
		for _, st := range open {
			setLive(b, st)
			ctx := teamCtxStatus(2, fileKeyA, tenant.StatusDeleted) // deliberately stale
			signed, ok := b.SignFileURLs(ctx, own)
			require.True(t, ok, "%q team signs its own file", st)
			require.True(t, strings.HasPrefix(signed, own+"?X-Amz-"), "%q: %s", st, signed)
		}
		for _, st := range closed {
			setLive(b, st)
			ctx := teamCtxStatus(2, fileKeyA, tenant.StatusActive) // deliberately stale
			_, ok := b.PrivateURLNeedle(ctx)
			require.False(t, ok, "%q team: nothing to sign", st)
			out, changed := b.SignFileURLs(ctx, own)
			require.False(t, changed, "%q team", st)
			require.Equal(t, own, out, "%q team's url stays bare (its private object answers 403)", st)
			out, changed = b.SignFileURLs(ctx, text)
			require.False(t, changed)
			require.Equal(t, text, out)
			require.Equal(t, own, b.SignFileURL(ctx, own))
		}
	})

	t.Run("file proxy", func(t *testing.T) {
		b, store := newProxyBucket(t, true)
		key := "probe/t/" + fileKeyA + "/probe/2026/july/a.webp"
		store.objects[key] = proxyObj{body: []byte("a"), contentType: "image/webp"}
		for _, st := range closed {
			setLive(b, st)
			_, err := b.OpenProxyObject(teamCtxStatus(2, fileKeyA, tenant.StatusActive), cdnURL(key))
			require.ErrorIs(t, err, ErrProxyNotFound, "%q team's own file answers 404", st)
			require.ErrorIs(t, err, ErrTeamFilesClosed)
		}
		require.Empty(t, store.log(), "a closed team's read never reaches the bucket")
		for _, st := range open {
			setLive(b, st)
			o, err := b.OpenProxyObject(teamCtxStatus(2, fileKeyA, tenant.StatusDeleted), cdnURL(key))
			require.NoError(t, err, "%q team reads its own file", st)
			require.Equal(t, "a", string(readAll(t, o)))
		}
	})

	t.Run("presigned urls", func(t *testing.T) {
		b := newSignBucket(t, nil)
		root := "lekalo-beta/t/" + fileKeyA + "/"
		pattern := root + patternObjectPathSegment + "/2026/november/p.dxf"
		for _, st := range closed {
			setLive(b, st)
			ctx := teamCtxStatus(2, fileKeyA, tenant.StatusActive)
			_, _, err := b.PresignPatternObject(ctx, pattern, false, "")
			require.ErrorIs(t, err, ErrTeamFilesClosed, "%q: pattern", st)
			_, _, err = b.PresignLibraryObject(ctx, root+libraryFolder+"/2026/november/f.pdf", false, "")
			require.ErrorIs(t, err, ErrTeamFilesClosed, "%q: library", st)
			_, _, err = b.PresignLibraryObjectShortLived(ctx, root+libraryFolder+"/2026/november/f.pdf", false, "")
			require.ErrorIs(t, err, ErrTeamFilesClosed, "%q: public library link", st)
			_, _, err = b.PresignArchiveObject(ctx, root+ArchiveSegment+"/2026/november/card.zip", time.Hour)
			require.ErrorIs(t, err, ErrTeamFilesClosed, "%q: archive", st)
		}
		for _, st := range open {
			setLive(b, st)
			u, _, err := b.PresignPatternObject(teamCtxStatus(2, fileKeyA, tenant.StatusDeleted), pattern, false, "")
			require.NoError(t, err, "%q team presigns its own pattern", st)
			require.Contains(t, u, "X-Amz-Signature=")
		}
	})

	t.Run("team one and teams mode off are never closed", func(t *testing.T) {
		require.True(t, (&Bucket{Config: &Config{TeamsMode: true}}).teamFilesReadable(
			tenant.With(t.Context(), tenant.Team{ID: tenant.TeamOneID})))
		require.True(t, (&Bucket{Config: &Config{TeamsMode: false}}).teamFilesReadable(
			teamCtxStatus(2, fileKeyA, tenant.StatusDeleted)))
	})

	t.Run("lookup failures close files", func(t *testing.T) {
		b := newSignBucket(t, nil)
		ctx := teamCtxStatus(2, fileKeyA, tenant.StatusActive)
		b.UseTeamLookup(nil)
		require.False(t, b.teamFilesReadable(ctx))
		b.UseTeamLookup(func(context.Context, int64) (tenant.Team, error) {
			return tenant.Team{}, errors.New("control plane down")
		})
		require.False(t, b.teamFilesReadable(ctx))
	})
}
