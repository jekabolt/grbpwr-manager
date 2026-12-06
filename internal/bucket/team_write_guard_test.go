package bucket

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/require"
)

// TestTeamUploadsLandInTheTeamFolder — every sized upload path and the direct-upload presign put a
// team's file under {base}/t/{file_key}/; team #1 and teams mode off keep today's keys.
//
// MUTATION: constructFullPath drops the team segments → red (keys outside the team folder; the
// write guard refuses them too).
func TestTeamUploadsLandInTheTeamFolder(t *testing.T) {
	b, store := newProxyBucket(t, true)
	ctx := teamCtx(2, fileKeyA)
	root := "probe/t/" + fileKeyA + "/"

	_, _, err := b.UploadLabelPDF(ctx, []byte("%PDF-1.7 label"), "label")
	require.NoError(t, err)
	_, err = b.UploadLibraryPreview(ctx, tinyPNG(t), "png")
	require.NoError(t, err)
	_, _, err = b.UploadPatternFile(ctx, []byte("0\nSECTION\n2\nHEADER\n"), "p")
	require.NoError(t, err)
	puts := 0
	for _, line := range store.log() {
		if key, ok := strings.CutPrefix(line, "PUT "); ok {
			puts++
			require.True(t, strings.HasPrefix(key, root), "team 2 PUT outside its folder: %s", key)
		}
	}
	require.Equal(t, 3, puts)

	for _, kind := range []string{DirectUploadLibrary, DirectUploadContent} {
		key, _, _, err := b.PresignDirectUpload(ctx, kind, "pdf", "application/pdf", "")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(key, root), "%s presign outside the team folder: %s", kind, key)
	}
	key, _, _, err := b.PresignDirectUpload(ctx, DirectUploadArchive, "zip", "application/zip", "imp1")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(key, root+ImportSegment+"/"), key)

	// Team #1 and mode off: legacy keys, byte for byte.
	one, oneStore := newProxyBucket(t, true)
	_, _, err = one.UploadLabelPDF(teamCtx(1, ""), []byte("%PDF-1.7 label"), "label")
	require.NoError(t, err)
	off, offStore := newProxyBucket(t, false)
	_, _, err = off.UploadLabelPDF(teamCtx(2, fileKeyA), []byte("%PDF-1.7 label"), "label")
	require.NoError(t, err)
	for _, l := range append(oneStore.log(), offStore.log()...) {
		if key, ok := strings.CutPrefix(l, "PUT "); ok {
			require.True(t, strings.HasPrefix(key, "probe/"+labelFolder+"/"), "legacy key changed: %s", key)
		}
	}
}

// TestWriteOutsideTheTeamFolderIsRefused — the package's two writes (put, presignPut) refuse a team
// key outside the team's folder, so a future key builder that forgets the prefix fails loudly
// instead of writing into team #1's space. Team #1, no team and mode off write as before.
//
// MUTATION: refuseWriteOutsideTeam returns nil → red.
func TestWriteOutsideTheTeamFolderIsRefused(t *testing.T) {
	b, store := newProxyBucket(t, true)
	two := teamCtx(2, fileKeyA)
	for _, key := range []string{
		"probe/" + patternFolder + "/2026/july/a.dxf", // team #1's space
		"probe/t/" + fileKeyB + "/x/a.bin",            // another team's folder
		ImportSegment + "/imp.zip",                    // team #1's root archive segment
		"probe/t/" + fileKeyA + "x/a.bin",             // a look-alike prefix
	} {
		_, err := b.put(two, key, bytes.NewReader([]byte("1")), 1, minio.PutObjectOptions{}, false)
		require.ErrorIs(t, err, ErrNotTeamObject, key)
		_, err = b.presignPut(two, key, "application/octet-stream", time.Minute)
		require.ErrorIs(t, err, ErrNotTeamObject, key)
	}
	require.Empty(t, store.log(), "nothing reached the bucket")

	_, err := b.put(two, "probe/t/"+fileKeyA+"/x/a.bin", bytes.NewReader([]byte("1")), 1, minio.PutObjectOptions{}, false)
	require.NoError(t, err)
	_, err = b.put(teamCtx(1, ""), "probe/x/a.bin", bytes.NewReader([]byte("1")), 1, minio.PutObjectOptions{}, false)
	require.NoError(t, err, "team #1 keeps its legacy keys")
	_, err = b.put(context.Background(), "probe/x/b.bin", bytes.NewReader([]byte("1")), 1, minio.PutObjectOptions{}, false)
	require.NoError(t, err, "no team: the key builders decide, as before")
	off, _ := newProxyBucket(t, false)
	_, err = off.put(two, "probe/x/c.bin", bytes.NewReader([]byte("1")), 1, minio.PutObjectOptions{}, false)
	require.NoError(t, err, "teams mode off: as before")
}
