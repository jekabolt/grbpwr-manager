package bucket

import (
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/stretchr/testify/require"
)

// A deleted team (the 30 days before the wipe), a pending sign-up, one in review and a ctx without a
// status get no link to their own files: no signature, no proxy read (404, before the bucket is
// asked), no presigned url. An active, provisioning or suspended (read-only) team keeps all three
// (teams-guard, 06.12).
func TestClosedTeamGetsNoFileLinks(t *testing.T) {
	closed := []tenant.Status{tenant.StatusDeleted, tenant.StatusPending, tenant.StatusReview, ""}
	open := []tenant.Status{tenant.StatusActive, tenant.StatusProvisioning, tenant.StatusSuspended}

	t.Run("signed urls", func(t *testing.T) {
		b := newSignBucket(t, nil)
		own := teamFileURL(fileKeyA, "a-og.webp")
		text := `{"img":"` + own + `"}`
		for _, st := range open {
			ctx := teamCtxStatus(2, fileKeyA, st)
			signed, ok := b.SignFileURLs(ctx, own)
			require.True(t, ok, "%q team signs its own file", st)
			require.True(t, strings.HasPrefix(signed, own+"?X-Amz-"), "%q: %s", st, signed)
		}
		for _, st := range closed {
			ctx := teamCtxStatus(2, fileKeyA, st)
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
			_, err := b.OpenProxyObject(teamCtxStatus(2, fileKeyA, st), cdnURL(key))
			require.ErrorIs(t, err, ErrProxyNotFound, "%q team's own file answers 404", st)
			require.ErrorIs(t, err, ErrTeamFilesClosed)
		}
		require.Empty(t, store.log(), "a closed team's read never reaches the bucket")
		for _, st := range open {
			o, err := b.OpenProxyObject(teamCtxStatus(2, fileKeyA, st), cdnURL(key))
			require.NoError(t, err, "%q team reads its own file", st)
			require.Equal(t, "a", string(readAll(t, o)))
		}
	})

	t.Run("presigned urls", func(t *testing.T) {
		b := newSignBucket(t, nil)
		root := "lekalo-beta/t/" + fileKeyA + "/"
		pattern := root + patternObjectPathSegment + "/2026/november/p.dxf"
		for _, st := range closed {
			ctx := teamCtxStatus(2, fileKeyA, st)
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
			u, _, err := b.PresignPatternObject(teamCtxStatus(2, fileKeyA, st), pattern, false, "")
			require.NoError(t, err, "%q team presigns its own pattern", st)
			require.Contains(t, u, "X-Amz-Signature=")
		}
	})

	t.Run("team one and teams mode off are never closed", func(t *testing.T) {
		require.True(t, teamFilesReadable(tenant.With(t.Context(), tenant.Team{ID: tenant.TeamOneID}), &Config{TeamsMode: true}))
		require.True(t, teamFilesReadable(teamCtxStatus(2, fileKeyA, tenant.StatusDeleted), &Config{TeamsMode: false}))
	})
}
