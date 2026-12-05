package bucket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
)

// directS3 is putS3 plus GET (the complete call reads the object back).
type directS3 struct{ *putS3 }

func (s directS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.putS3.ServeHTTP(w, r)
		return
	}
	s.mu.Lock()
	b, ok := s.objects[strings.TrimPrefix(r.URL.Path, "/meter-bucket/")]
	s.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>x</Message></Error>`))
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("ETag", `"e"`)
	w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	_, _ = w.Write(b)
}

// newDirectBucket is newMeterBucket over directS3, with the TLS client the browser side uses.
func newDirectBucket(t *testing.T, teamsMode bool) (*Bucket, *putS3, *fakeMeter, *http.Client) {
	t.Helper()
	store := &putS3{objects: map[string][]byte{}}
	srv := httptest.NewTLSServer(directS3{store})
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cli, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4("probe", "probe12345", ""),
		Secure:       true,
		Transport:    srv.Client().Transport,
		Region:       "us-east-1",
		BucketLookup: minio.BucketLookupPath,
	})
	require.NoError(t, err)
	m := &fakeMeter{}
	b := &Bucket{Client: cli, Config: &Config{S3BucketName: "meter-bucket", BaseFolder: "probe", TeamsMode: teamsMode}}
	b.SetStorageMeter(m)
	return b, store, m, srv.Client()
}

const directImportID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

func TestDirectUploadKeyShapes(t *testing.T) {
	b, _, _, _ := newDirectBucket(t, true)
	team := teamCtx(2, fileKeyA)
	root := "probe/t/" + fileKeyA + "/"

	key, err := b.directUploadKey(team, DirectUploadLibrary, "PDF", "")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(key, root+libraryFolder+"/"), key)
	require.True(t, strings.HasSuffix(key, ".pdf"), key)

	key, err = b.directUploadKey(team, DirectUploadContent, "jpg", "")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(key, root+directUploadStagingFolder+"/"), key)
	require.True(t, strings.HasSuffix(key, ".jpg"), key)

	key, err = b.directUploadKey(team, DirectUploadArchive, "whatever", directImportID)
	require.NoError(t, err)
	require.Equal(t, root+ImportSegment+"/"+directImportID+archiveNameExt, key)

	// An extension that is not key-safe falls back, it is never spliced into the key.
	key, err = b.directUploadKey(team, DirectUploadLibrary, "../x", "")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(key, "."+libraryFallbackExt), key)

	_, err = b.directUploadKey(team, "avatar", "png", "")
	require.ErrorIs(t, err, ErrDirectUploadKind)
	_, err = b.directUploadKey(team, DirectUploadArchive, "zip", "../evil")
	require.ErrorIs(t, err, ErrInvalidArchiveUpload)
	// Teams mode without a team in ctx mints nothing.
	_, err = b.directUploadKey(context.Background(), DirectUploadLibrary, "pdf", "")
	require.Error(t, err)

	// Teams mode off: the legacy layout, same as the multipart twins.
	legacy, _, _, _ := newDirectBucket(t, false)
	key, err = legacy.directUploadKey(context.Background(), DirectUploadLibrary, "pdf", "")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(key, "probe/"+libraryFolder+"/"), key)
	key, err = legacy.directUploadKey(context.Background(), DirectUploadArchive, "zip", directImportID)
	require.NoError(t, err)
	require.Equal(t, ImportSegment+"/"+directImportID+archiveNameExt, key)
}

func TestPresignDirectUploadSignsContentTypeNoACL(t *testing.T) {
	b, store, _, browser := newDirectBucket(t, true)
	ctx := teamCtx(2, fileKeyA)

	key, raw, expiresAt, err := b.PresignDirectUpload(ctx, DirectUploadLibrary, "pdf", "application/pdf", "")
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(DirectUploadPutTTL), expiresAt, 5*time.Second)

	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, "/meter-bucket/"+key, u.Path)
	q := u.Query()
	require.Equal(t, "900", q.Get("X-Amz-Expires"))
	signed := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	require.Contains(t, signed, "content-type")
	require.NotContains(t, signed, "x-amz-acl")
	for k := range q {
		require.NotEqual(t, "x-amz-acl", strings.ToLower(k))
	}

	// The browser's half: PUT the bytes with the signed type. Then the server's half reads them.
	req, err := http.NewRequest(http.MethodPut, raw, bytes.NewReader([]byte("%PDF-1.7 body")))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/pdf")
	resp, err := browser.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, store.objects, key)

	size, err := b.StatDirectUpload(ctx, key)
	require.NoError(t, err)
	require.Equal(t, int64(len("%PDF-1.7 body")), size)

	rc, err := b.OpenDirectUpload(ctx, key)
	require.NoError(t, err)
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	require.Equal(t, "%PDF-1.7 body", string(body))

	require.NoError(t, b.DiscardDirectUpload(ctx, key))
	_, err = b.StatDirectUpload(ctx, key)
	require.ErrorIs(t, err, ErrDirectUploadMissing)
}

func TestPresignDirectUploadDefaultsContentType(t *testing.T) {
	b, _, _, _ := newDirectBucket(t, false)
	_, raw, _, err := b.PresignDirectUpload(context.Background(), DirectUploadContent, "jpg", "  ", "")
	require.NoError(t, err)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Contains(t, strings.Split(u.Query().Get("X-Amz-SignedHeaders"), ";"), "content-type")
}

func TestStatDirectUploadMissing(t *testing.T) {
	b, _, _, _ := newDirectBucket(t, true)
	ctx := teamCtx(2, fileKeyA)
	key, err := b.directUploadKey(ctx, DirectUploadContent, "png", "")
	require.NoError(t, err)
	_, err = b.StatDirectUpload(ctx, key)
	require.ErrorIs(t, err, ErrDirectUploadMissing)
}

// The guard: a complete call can only ever touch a key a presign of this package would mint, and in
// teams mode only one of the caller's team.
func TestDirectUploadGuardRefusesForeignKeys(t *testing.T) {
	b, store, _, _ := newDirectBucket(t, true)
	ctx := teamCtx(2, fileKeyA)

	foreign := "probe/t/" + fileKeyB + "/" + libraryFolder + "/2026/december/x.pdf"
	store.objects[foreign] = []byte("other team")
	_, err := b.StatDirectUpload(ctx, foreign)
	require.ErrorIs(t, err, ErrNotTeamObject)
	require.ErrorIs(t, b.DiscardDirectUpload(ctx, foreign), ErrNotTeamObject)
	require.Contains(t, store.objects, foreign)

	for _, key := range []string{
		"probe/t/" + fileKeyA + "/2026/december/media.jpg", // not a direct-upload folder
		"probe/t/" + fileKeyA + "/" + libraryFolder,        // a folder, not an object
		"probe/t/" + fileKeyA + "/" + libraryFolder + "/../x.pdf",
		"",
	} {
		_, err := b.StatDirectUpload(ctx, key)
		require.ErrorIs(t, err, ErrDirectUploadKey, key)
		_, err = b.OpenDirectUpload(ctx, key)
		require.ErrorIs(t, err, ErrDirectUploadKey, key)
		require.ErrorIs(t, b.DiscardDirectUpload(ctx, key), ErrDirectUploadKey, key)
	}
}

func TestAdmitDirectUploadMeters(t *testing.T) {
	b, _, m, _ := newDirectBucket(t, true)
	ctx := teamCtx(2, fileKeyA)

	require.NoError(t, b.AdmitDirectUpload(ctx, 42))
	require.Equal(t, []int64{42}, m.reserved)
	require.Equal(t, []bool{false}, m.streams)
	require.Empty(t, m.added)

	b.ReleaseDirectUpload(ctx, 42)
	require.Equal(t, []int64{-42}, m.added)

	m.full = true
	require.ErrorIs(t, b.AdmitDirectUpload(ctx, 7), ErrStorageFull)
	require.Equal(t, []int64{-42}, m.added) // nothing counted for a refusal

	// A meter that is not «full» but broken lets the upload pass and still counts the bytes.
	m.full = false
	m.reserveErr = errors.New("meter down")
	require.NoError(t, b.AdmitDirectUpload(ctx, 9))
	require.Equal(t, []int64{-42, 9}, m.added)
}

func TestStorageRoomForIsAProbe(t *testing.T) {
	b, _, m, _ := newDirectBucket(t, true)
	ctx := teamCtx(2, fileKeyA)

	require.NoError(t, b.StorageRoomFor(ctx, 100))
	require.Equal(t, []int64{100}, m.reserved)
	require.Equal(t, []int64{-100}, m.added) // given back at once

	m.full = true
	require.ErrorIs(t, b.StorageRoomFor(ctx, 100), ErrStorageFull)

	m.full = false
	m.reserveErr = errors.New("meter down")
	require.NoError(t, b.StorageRoomFor(ctx, 100))

	// Teams mode off: nothing is metered at all.
	legacy, _, lm, _ := newDirectBucket(t, false)
	require.NoError(t, legacy.StorageRoomFor(context.Background(), 100))
	require.NoError(t, legacy.AdmitDirectUpload(context.Background(), 100))
	legacy.ReleaseDirectUpload(context.Background(), 100)
	require.Empty(t, lm.reserved)
	require.Empty(t, lm.added)
}
