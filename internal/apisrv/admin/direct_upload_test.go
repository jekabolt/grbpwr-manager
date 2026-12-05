package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	duLibraryKey = "probe/files-library/2026/december/m-0123.pdf"
	duContentKey = "probe/uploads-staging/2026/december/m-0123.jpg"
	duArchiveKey = "techcard-imports/ABCDEFGHIJKLMNOPQRSTUVWXYZ.zip"
	duImportID   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

func duCtx(user string, perms map[string]entity.AccessLevel) context.Context {
	return authsrv.PutAdminUsername(authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{Perms: perms}), user)
}

func duFilesWriter() context.Context {
	return duCtx("max", map[string]entity.AccessLevel{rbac.SectionFiles: entity.AccessWrite})
}

func duContentWriter() context.Context {
	return duCtx("max", map[string]entity.AccessLevel{rbac.SectionContent: entity.AccessWrite})
}

func duArchiveWriter() context.Context {
	return duCtx("im", map[string]entity.AccessLevel{rbac.SectionTechCards: entity.AccessWrite})
}

// duServer: strict mocks — a call the test did not expect fails it, which is how "nothing was
// stored / counted / deleted" is proved below.
func duServer(t *testing.T) (*Server, *mocks.MockFileStore, *mocks.MockFiles, *mocks.MockRepository) {
	t.Helper()
	fs := mocks.NewMockFileStore(t)
	files := mocks.NewMockFiles(t)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Files().Return(files).Maybe()
	s := &Server{repo: repo, bucket: fs}
	require.NoError(t, s.SetDirectUploadPepper("test-pepper"))
	return s, fs, files, repo
}

// duToken mints the token a presign would have handed to the caller in ctx.
func duToken(t *testing.T, s *Server, ctx context.Context, kind, key string, size int64, ct, importID string) string {
	t.Helper()
	team, user, userID := directUploadCaller(ctx)
	tok, err := s.directUploads.sign(directUploadClaims{
		Kind: kind, Key: key, Team: team, User: user, UserID: userID,
		Size: size, ContentType: ct, ImportID: importID,
	})
	require.NoError(t, err)
	return tok
}

func duServe(t *testing.T, h http.Handler, ctx context.Context, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	switch b := body.(type) {
	case string:
		raw = []byte(b)
	default:
		var err error
		raw, err = json.Marshal(b)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(raw)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func duError(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), "body: %s", w.Body.String())
	return body.Error
}

// ────────────────────────────── presign ──────────────────────────────

func TestDirectPresignLibrary(t *testing.T) {
	s, fs, _, _ := duServer(t)
	exp := time.Now().Add(bucket.DirectUploadPutTTL)
	fs.EXPECT().StorageRoomFor(mock.Anything, int64(1000)).Return(nil)
	fs.EXPECT().PresignDirectUpload(mock.Anything, bucket.DirectUploadLibrary, "pdf", "application/pdf", "").
		Return(duLibraryKey, "https://bucket.example/put?sig", exp, nil)

	w := duServe(t, s.DirectUploadPresignHandler(), duFilesWriter(), map[string]any{
		"kind": "library", "file_name": "mockup.pdf", "content_type": "application/pdf; charset=binary", "size": 1000,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp presignResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, "https://bucket.example/put?sig", resp.URL)
	require.Equal(t, http.MethodPut, resp.Method)
	require.Equal(t, map[string]string{"Content-Type": "application/pdf"}, resp.Headers)
	at, err := time.Parse(time.RFC3339, resp.ExpiresAt)
	require.NoError(t, err)
	require.WithinDuration(t, exp, at, time.Second)

	c, err := s.directUploads.verify(resp.Token)
	require.NoError(t, err)
	require.Equal(t, bucket.DirectUploadLibrary, c.Kind)
	require.Equal(t, duLibraryKey, c.Key)
	require.Equal(t, "max", c.User)
	require.Equal(t, int64(1000), c.Size)
	require.Equal(t, "application/pdf", c.ContentType)
	require.Empty(t, c.ImportID)
}

func TestDirectPresignArchiveMintsImportID(t *testing.T) {
	s, fs, _, _ := duServer(t)
	var minted string
	fs.EXPECT().StorageRoomFor(mock.Anything, int64(5000)).Return(nil)
	fs.EXPECT().PresignDirectUpload(mock.Anything, bucket.DirectUploadArchive, "zip", "application/zip", mock.Anything).
		RunAndReturn(func(_ context.Context, _, _, _, importID string) (string, string, time.Time, error) {
			minted = importID
			return "techcard-imports/" + importID + ".zip", "https://bucket.example/put", time.Now(), nil
		})

	// Whatever the browser calls a zip, the signed type is application/zip.
	w := duServe(t, s.DirectUploadPresignHandler(), duArchiveWriter(), map[string]any{
		"kind": "archive", "file_name": "card.zip", "content_type": "application/x-zip-compressed", "size": 5000,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp presignResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, "application/zip", resp.Headers["Content-Type"])
	require.Len(t, minted, tcupImportIDLen)
	c, err := s.directUploads.verify(resp.Token)
	require.NoError(t, err)
	require.Equal(t, minted, c.ImportID)
	require.Equal(t, "techcard-imports/"+minted+".zip", c.Key)
}

func TestDirectPresignRefusals(t *testing.T) {
	s, fs, _, _ := duServer(t)
	h := s.DirectUploadPresignHandler()
	lib := func(size int64) map[string]any {
		return map[string]any{"kind": "library", "file_name": "a.pdf", "content_type": "application/pdf", "size": size}
	}

	// The section decides, per kind: files:read may not, files:write may not import an archive.
	readOnly := duCtx("max", map[string]entity.AccessLevel{rbac.SectionFiles: entity.AccessRead})
	require.Equal(t, http.StatusForbidden, duServe(t, h, readOnly, lib(10)).Code)
	require.Equal(t, http.StatusForbidden, duServe(t, h, context.Background(), lib(10)).Code)
	w := duServe(t, h, duFilesWriter(), map[string]any{"kind": "archive", "file_name": "a.zip", "size": 10})
	require.Equal(t, http.StatusForbidden, w.Code)
	w = duServe(t, h, duFilesWriter(), map[string]any{"kind": "content", "file_name": "a.jpg", "size": 10})
	require.Equal(t, http.StatusForbidden, w.Code)

	// The kind's feature is off for the workspace.
	off := authsrv.PutWorkspace(duFilesWriter(), authsrv.Workspace{Features: []feature.Key{feature.Core, feature.Media}})
	w = duServe(t, h, off, lib(10))
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Equal(t, "feature_off", duError(t, w))

	require.Equal(t, http.StatusBadRequest, duServe(t, h, duFilesWriter(), map[string]any{"kind": "avatar", "size": 1}).Code)
	require.Equal(t, http.StatusBadRequest, duServe(t, h, duFilesWriter(), `{"kind":"library","size":1,"acl":"public-read"}`).Code)
	require.Equal(t, http.StatusBadRequest, duServe(t, h, duFilesWriter(), `not json`).Code)
	require.Equal(t, http.StatusBadRequest, duServe(t, h, duFilesWriter(), lib(0)).Code)
	require.Equal(t, http.StatusBadRequest, duServe(t, h, duFilesWriter(), map[string]any{"kind": "library", "file_name": "", "size": 1}).Code)

	// Over the kind's ceiling: 413 before the meter or the bucket is asked anything.
	w = duServe(t, h, duFilesWriter(), lib(maxDirectLibraryBytes+1))
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Contains(t, duError(t, w), "95 MiB")

	// The team's cap.
	fs.EXPECT().StorageRoomFor(mock.Anything, int64(10)).Return(bucket.ErrStorageFull).Once()
	w = duServe(t, h, duFilesWriter(), lib(10))
	require.Equal(t, http.StatusInsufficientStorage, w.Code)
	require.Equal(t, "storage full", duError(t, w))
}

func TestDirectPresignNotConfigured(t *testing.T) {
	s := &Server{}
	w := duServe(t, s.DirectUploadPresignHandler(), duFilesWriter(), map[string]any{"kind": "library", "size": 1})
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// ────────────────────────────── library complete ──────────────────────────────

func duStoredFile(id int, sha string) *entity.LibraryFile {
	return &entity.LibraryFile{
		Id: id,
		LibraryFileInsert: entity.LibraryFileInsert{
			ObjectKey: duLibraryKey, FileName: "mockup.pdf", ContentType: "application/pdf",
			SizeBytes: 13, Sha256: sha, UploadedBy: "max",
		},
	}
}

func duPresignReads(fs *mocks.MockFileStore) {
	fs.EXPECT().PresignLibraryObject(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return("https://signed.example/x", time.Now().Add(time.Hour), nil).Maybe()
}

func TestDirectFileCompleteStoresTheRow(t *testing.T) {
	s, fs, files, _ := duServer(t)
	ctx := duFilesWriter()
	body := []byte("%PDF-1.7 body")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])

	files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows).Once()
	fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(int64(len(body)), nil)
	fs.EXPECT().OpenDirectUpload(mock.Anything, duLibraryKey).Return(io.NopCloser(bytes.NewReader(body)), nil)
	fs.EXPECT().AdmitDirectUpload(mock.Anything, int64(len(body))).Return(nil)
	files.EXPECT().AddFile(mock.Anything, mock.MatchedBy(func(f *entity.LibraryFileInsert) bool {
		return f.ObjectKey == duLibraryKey && f.Sha256 == sha && f.SizeBytes == int64(len(body)) &&
			f.ContentType == "application/pdf" && f.UploadedBy == "max" && f.FileName == "mockup.pdf" &&
			!f.PreviewObjectKey.Valid
	}), []int{3}, []string{"lookbook"}).Return(7, nil)
	files.EXPECT().GetFileById(mock.Anything, 7).Return(duStoredFile(7, sha), nil)
	files.EXPECT().FindFilesBySha256(mock.Anything, sha).Return([]entity.LibraryFile{
		{Id: 7}, {Id: 4, LibraryFileInsert: entity.LibraryFileInsert{FileName: "old.pdf"}},
	}, nil)
	duPresignReads(fs)

	w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
		"token":     duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, int64(len(body)), "application/pdf", ""),
		"file_name": "mockup.pdf", "topic_ids": []int{3}, "new_topics": []string{"lookbook"},
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// The multipart route's response shape: {file: <protojson LibraryFile>, duplicates: [...]}.
	var resp struct {
		File struct {
			Id       int32  `json:"id"`
			FileName string `json:"fileName"`
			Sha256   string `json:"sha256"`
		} `json:"file"`
		Duplicates []struct {
			Id       int32  `json:"id"`
			FileName string `json:"file_name"`
		} `json:"duplicates"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int32(7), resp.File.Id)
	require.Equal(t, sha, resp.File.Sha256)
	require.Len(t, resp.Duplicates, 1)
	require.Equal(t, int32(4), resp.Duplicates[0].Id)
}

// A second completion of the same token answers the first one's row: no second row, no second
// admission, no stat, no delete.
func TestDirectFileCompleteIsIdempotent(t *testing.T) {
	s, fs, files, _ := duServer(t)
	ctx := duFilesWriter()
	files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(7, nil)
	files.EXPECT().GetFileById(mock.Anything, 7).Return(duStoredFile(7, "abc"), nil)
	files.EXPECT().FindFilesBySha256(mock.Anything, "abc").Return(nil, nil)
	duPresignReads(fs)

	w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
		"token":     duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", ""),
		"file_name": "mockup.pdf",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"id":7`)
}

// Two completions racing: the loser's AddFile hits the UNIQUE object key, gives its admission back
// and answers the winner's row — the object is the winner's, it is not deleted.
func TestDirectFileCompleteRaceAnswersTheWinner(t *testing.T) {
	s, fs, files, repo := duServer(t)
	ctx := duFilesWriter()
	body := []byte("0123456789abc")
	dup := errors.New("Error 1062: Duplicate entry")

	files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows).Once()
	fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(int64(len(body)), nil)
	fs.EXPECT().OpenDirectUpload(mock.Anything, duLibraryKey).Return(io.NopCloser(bytes.NewReader(body)), nil)
	fs.EXPECT().AdmitDirectUpload(mock.Anything, int64(len(body))).Return(nil)
	files.EXPECT().AddFile(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(0, dup)
	repo.EXPECT().IsErrUniqueViolation(dup).Return(true)
	files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(9, nil).Once()
	fs.EXPECT().ReleaseDirectUpload(mock.Anything, int64(len(body))).Return()
	files.EXPECT().GetFileById(mock.Anything, 9).Return(duStoredFile(9, "abc"), nil)
	files.EXPECT().FindFilesBySha256(mock.Anything, "abc").Return(nil, nil)
	duPresignReads(fs)

	w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
		"token":     duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, int64(len(body)), "application/pdf", ""),
		"file_name": "mockup.pdf",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"id":9`)
}

func TestDirectFileCompleteObjectChecks(t *testing.T) {
	t.Run("never uploaded", func(t *testing.T) {
		s, fs, files, _ := duServer(t)
		ctx := duFilesWriter()
		files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows)
		fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(0, bucket.ErrDirectUploadMissing)
		w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", ""), "file_name": "a.pdf",
		})
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	})
	t.Run("larger than declared", func(t *testing.T) {
		s, fs, files, _ := duServer(t)
		ctx := duFilesWriter()
		files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows)
		fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(14, nil)
		fs.EXPECT().DiscardDirectUpload(mock.Anything, duLibraryKey).Return(nil).Once()
		w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", ""), "file_name": "a.pdf",
		})
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
	})
	t.Run("empty", func(t *testing.T) {
		s, fs, files, _ := duServer(t)
		ctx := duFilesWriter()
		files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows)
		fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(0, nil)
		fs.EXPECT().DiscardDirectUpload(mock.Anything, duLibraryKey).Return(nil).Once()
		w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", ""), "file_name": "a.pdf",
		})
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})
	t.Run("team at its cap", func(t *testing.T) {
		s, fs, files, _ := duServer(t)
		ctx := duFilesWriter()
		files.EXPECT().GetFileIdByObjectKey(mock.Anything, duLibraryKey).Return(0, sql.ErrNoRows)
		fs.EXPECT().StatDirectUpload(mock.Anything, duLibraryKey).Return(3, nil)
		fs.EXPECT().OpenDirectUpload(mock.Anything, duLibraryKey).Return(io.NopCloser(strings.NewReader("abc")), nil)
		fs.EXPECT().AdmitDirectUpload(mock.Anything, int64(3)).Return(bucket.ErrStorageFull)
		fs.EXPECT().DiscardDirectUpload(mock.Anything, duLibraryKey).Return(nil).Once()
		w := duServe(t, s.FileUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", ""), "file_name": "a.pdf",
		})
		require.Equal(t, http.StatusInsufficientStorage, w.Code, w.Body.String())
	})
}

func TestDirectFileCompleteTokenRefusals(t *testing.T) {
	s, _, _, _ := duServer(t)
	h := s.FileUploadCompleteHandler()
	ctx := duFilesWriter()
	good := duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", "")

	// No section, no body read.
	require.Equal(t, http.StatusForbidden, duServe(t, h, context.Background(), map[string]any{"token": good}).Code)

	w := duServe(t, h, ctx, map[string]any{"token": good + "x", "file_name": "a.pdf"})
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, errUploadTokenInvalid.Error(), duError(t, w))

	// Another admin of the same team cannot complete max's upload.
	eve := duCtx("eve", map[string]entity.AccessLevel{rbac.SectionFiles: entity.AccessWrite})
	require.Equal(t, http.StatusForbidden, duServe(t, h, eve, map[string]any{"token": good, "file_name": "a.pdf"}).Code)

	// A content token is not a library token.
	content := duToken(t, s, ctx, bucket.DirectUploadContent, duContentKey, 13, "image/jpeg", "")
	w = duServe(t, h, ctx, map[string]any{"token": content, "file_name": "a.pdf"})
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, errUploadTokenKind.Error(), duError(t, w))

	// An expired token.
	now := s.directUploads.now
	s.directUploads.now = func() time.Time { return time.Now().Add(-2 * directUploadCompleteTTL) }
	old := duToken(t, s, ctx, bucket.DirectUploadLibrary, duLibraryKey, 13, "application/pdf", "")
	s.directUploads.now = now
	w = duServe(t, h, ctx, map[string]any{"token": old, "file_name": "a.pdf"})
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, errUploadTokenExpired.Error(), duError(t, w))

	// Bad preview.
	w = duServe(t, h, ctx, map[string]any{"token": good, "file_name": "a.pdf", "preview_b64": "%%%"})
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestDecodePreviewB64(t *testing.T) {
	raw, err := decodePreviewB64("data:image/png;base64,iVBORw0KGgo=")
	require.NoError(t, err)
	require.Equal(t, []byte("\x89PNG\r\n\x1a\n"), raw)
	raw, err = decodePreviewB64("iVBORw0KGgo=")
	require.NoError(t, err)
	require.Len(t, raw, 8)
	raw, err = decodePreviewB64("")
	require.NoError(t, err)
	require.Nil(t, raw)
	_, err = decodePreviewB64(strings.Repeat("A", (maxUploadPreviewBytes/3+8)*4))
	require.ErrorIs(t, err, errPreviewTooLarge)
}

// ────────────────────────────── content image complete ──────────────────────────────

func TestDirectContentImageComplete(t *testing.T) {
	s, fs, _, _ := duServer(t)
	s.repo = nil // recordUploadMeta is not this test's business
	ctx := duContentWriter()
	img := []byte("jpeg bytes, decoded by the bucket")

	fs.EXPECT().StatDirectUpload(mock.Anything, duContentKey).Return(int64(len(img)), nil)
	fs.EXPECT().OpenDirectUpload(mock.Anything, duContentKey).Return(io.NopCloser(bytes.NewReader(img)), nil)
	fs.EXPECT().DiscardDirectUpload(mock.Anything, duContentKey).Return(nil).Once()
	fs.EXPECT().GetBaseFolder().Return("probe")
	fs.EXPECT().UploadContentImageBytes(mock.Anything, img, "image/jpeg", "probe", mock.Anything).
		Return(&pb_common.MediaFull{Id: 41, Media: &pb_common.MediaItem{
			FullSize: &pb_common.MediaInfo{MediaUrl: "https://cdn.example/probe/a.webp", Width: 10, Height: 20},
		}}, nil)
	signed := false
	s.SetResponseURLSigner(func(_ context.Context, m proto.Message) proto.Message {
		signed = true
		return m
	})

	w := duServe(t, s.ContentImageCompleteHandler(), ctx, map[string]any{
		"token":     duToken(t, s, ctx, bucket.DirectUploadContent, duContentKey, int64(len(img)), "image/jpeg", ""),
		"file_name": "look.jpg",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, signed)
	// The gateway's bytes: camelCase, unpopulated fields present.
	require.Contains(t, w.Body.String(), `"media":{`)
	require.Contains(t, w.Body.String(), `"fullSize":{`)
	require.Contains(t, w.Body.String(), `"mediaUrl":"https://cdn.example/probe/a.webp"`)
}

func TestDirectContentImageCompleteRefusals(t *testing.T) {
	t.Run("files:write is not content:write", func(t *testing.T) {
		s, _, _, _ := duServer(t)
		w := duServe(t, s.ContentImageCompleteHandler(), duFilesWriter(), map[string]any{"token": "x"})
		require.Equal(t, http.StatusForbidden, w.Code)
	})
	t.Run("preserve_original of a non-image", func(t *testing.T) {
		s, fs, _, _ := duServer(t)
		ctx := duContentWriter()
		raw := []byte("this is a sentence, not an image")
		fs.EXPECT().StatDirectUpload(mock.Anything, duContentKey).Return(int64(len(raw)), nil)
		fs.EXPECT().OpenDirectUpload(mock.Anything, duContentKey).Return(io.NopCloser(bytes.NewReader(raw)), nil)
		fs.EXPECT().DiscardDirectUpload(mock.Anything, duContentKey).Return(nil).Once() // staging always goes
		w := duServe(t, s.ContentImageCompleteHandler(), ctx, map[string]any{
			"token":             duToken(t, s, ctx, bucket.DirectUploadContent, duContentKey, int64(len(raw)), "image/heic", ""),
			"preserve_original": true,
		})
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})
	t.Run("storage full", func(t *testing.T) {
		s, fs, _, _ := duServer(t)
		ctx := duContentWriter()
		raw := []byte("img")
		fs.EXPECT().StatDirectUpload(mock.Anything, duContentKey).Return(3, nil)
		fs.EXPECT().OpenDirectUpload(mock.Anything, duContentKey).Return(io.NopCloser(bytes.NewReader(raw)), nil)
		fs.EXPECT().DiscardDirectUpload(mock.Anything, duContentKey).Return(nil).Once()
		fs.EXPECT().GetBaseFolder().Return("probe")
		fs.EXPECT().UploadContentImageBytes(mock.Anything, raw, "image/png", "probe", mock.Anything).Return(nil, bucket.ErrStorageFull)
		w := duServe(t, s.ContentImageCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadContent, duContentKey, 3, "image/png", ""),
		})
		require.Equal(t, http.StatusInsufficientStorage, w.Code, w.Body.String())
	})
}

// ────────────────────────────── tech-card archive complete ──────────────────────────────

func duArchiveServer(t *testing.T) (*Server, *mocks.MockTechCards, *mocks.MockFileStore) {
	t.Helper()
	s, cards, fs := tcupServer(t)
	require.NoError(t, s.SetDirectUploadPepper("test-pepper"))
	return s, cards, fs
}

func duArchiveReader(fs *mocks.MockFileStore, archive []byte) {
	fs.EXPECT().GetImportObjectReaderAt(mock.Anything, duArchiveKey).
		RunAndReturn(func(context.Context, string) (dependency.ReaderAtCloser, int64, error) {
			return tcupReaderAt{bytes.NewReader(archive)}, int64(len(archive)), nil
		})
}

func TestDirectArchiveCompleteRecordsTheImport(t *testing.T) {
	s, cards, fs := duArchiveServer(t)
	ctx := duArchiveWriter()
	archive := tcupArchive(t, tcupManifestJSON("", ""), nil)

	cards.EXPECT().GetTechCardImportByImportID(mock.Anything, duImportID).
		Return(entity.TechCardArchiveImportRecord{}, sql.ErrNoRows)
	fs.EXPECT().StatDirectUpload(mock.Anything, duArchiveKey).Return(int64(len(archive)), nil)
	fs.EXPECT().AdmitDirectUpload(mock.Anything, int64(len(archive))).Return(nil)
	duArchiveReader(fs, archive)
	row := tcupExpectRow(cards)

	w := duServe(t, s.TechCardArchiveUploadCompleteHandler(), ctx, map[string]any{
		"token": duToken(t, s, ctx, bucket.DirectUploadArchive, duArchiveKey, int64(len(archive)), "application/zip", duImportID),
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	importID, dryRun, rep := tcupDecode(t, w)
	require.Equal(t, duImportID, importID)
	require.True(t, dryRun)
	require.Equal(t, "GRB-SS26-014", rep.GetStyleNumber())
	require.NotNil(t, *row)
	require.Equal(t, duImportID, (*row).importID)
	require.Equal(t, duArchiveKey, (*row).objectKey)
	require.Equal(t, "im", (*row).importedBy)
}

// A repeated completion re-reads the recorded import: no stat, no admission, no second row.
func TestDirectArchiveCompleteIsIdempotent(t *testing.T) {
	s, cards, fs := duArchiveServer(t)
	ctx := duArchiveWriter()
	archive := tcupArchive(t, tcupManifestJSON("", ""), nil)
	cards.EXPECT().GetTechCardImportByImportID(mock.Anything, duImportID).
		Return(entity.TechCardArchiveImportRecord{ImportID: duImportID, ObjectKey: duArchiveKey}, nil)
	duArchiveReader(fs, archive)

	w := duServe(t, s.TechCardArchiveUploadCompleteHandler(), ctx, map[string]any{
		"token": duToken(t, s, ctx, bucket.DirectUploadArchive, duArchiveKey, int64(len(archive)), "application/zip", duImportID),
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	importID, _, _ := tcupDecode(t, w)
	require.Equal(t, duImportID, importID)
}

func TestDirectArchiveCompleteRefusals(t *testing.T) {
	t.Run("import row of another object", func(t *testing.T) {
		s, cards, _ := duArchiveServer(t)
		ctx := duArchiveWriter()
		cards.EXPECT().GetTechCardImportByImportID(mock.Anything, duImportID).
			Return(entity.TechCardArchiveImportRecord{ImportID: duImportID, ObjectKey: "techcard-imports/other.zip"}, nil)
		w := duServe(t, s.TechCardArchiveUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadArchive, duArchiveKey, 10, "application/zip", duImportID),
		})
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	})
	t.Run("not an archive", func(t *testing.T) {
		s, cards, fs := duArchiveServer(t)
		ctx := duArchiveWriter()
		junk := []byte("this is not a zip, it is a sentence")
		cards.EXPECT().GetTechCardImportByImportID(mock.Anything, duImportID).
			Return(entity.TechCardArchiveImportRecord{}, sql.ErrNoRows)
		fs.EXPECT().StatDirectUpload(mock.Anything, duArchiveKey).Return(int64(len(junk)), nil)
		fs.EXPECT().AdmitDirectUpload(mock.Anything, int64(len(junk))).Return(nil)
		duArchiveReader(fs, junk)
		// Admitted, so it leaves through the metered delete.
		fs.EXPECT().RemoveObjectsByKeys(mock.Anything, duArchiveKey).Return(nil).Once()
		row := tcupExpectRow(cards)
		w := duServe(t, s.TechCardArchiveUploadCompleteHandler(), ctx, map[string]any{
			"token": duToken(t, s, ctx, bucket.DirectUploadArchive, duArchiveKey, int64(len(junk)), "application/zip", duImportID),
		})
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Nil(t, *row)
	})
	t.Run("files:write is not tech_cards:write", func(t *testing.T) {
		s, _, _ := duArchiveServer(t)
		w := duServe(t, s.TechCardArchiveUploadCompleteHandler(), duFilesWriter(), map[string]any{"token": "x"})
		require.Equal(t, http.StatusForbidden, w.Code)
	})
}
