package fileaccess

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/patterntoken"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

type fakeFolders struct {
	links    map[int]*entity.LibraryFolderLinkTarget
	items    map[int][]entity.LibraryFolderPublicItem
	files    map[[2]int]*entity.LibraryFileLinkTarget
	media    map[[2]int]*entity.LibraryFolderPublicMedia
	recorded map[int]int64
	zipped   []int
}

func (f *fakeFolders) GetFolderByPublicLink(_ context.Context, id int) (*entity.LibraryFolderLinkTarget, error) {
	if r, ok := f.links[id]; ok {
		return r, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeFolders) ListFolderPublicItems(_ context.Context, id int) ([]entity.LibraryFolderPublicItem, error) {
	return f.items[id], nil
}

func (f *fakeFolders) GetFolderPublicZip(_ context.Context, id int) (*entity.LibraryFolderZip, error) {
	f.zipped = append(f.zipped, id)
	return &entity.LibraryFolderZip{Root: entity.LibraryFolder{Id: id, Name: "stored name"}}, nil
}

type fakeZipper struct{ snapshots []*entity.LibraryFolderZip }

func (z *fakeZipper) WriteSnapshot(w http.ResponseWriter, _ *http.Request, snapshot *entity.LibraryFolderZip) {
	z.snapshots = append(z.snapshots, snapshot)
	w.Header().Set("Content-Type", "application/zip")
	_, _ = w.Write([]byte("ZIP"))
}

func (f *fakeFolders) GetFolderPublicFile(_ context.Context, folderID, fileID int) (*entity.LibraryFileLinkTarget, error) {
	if r, ok := f.files[[2]int{folderID, fileID}]; ok {
		return r, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeFolders) GetFolderPublicMedia(_ context.Context, folderID, mediaID int) (*entity.LibraryFolderPublicMedia, error) {
	if r, ok := f.media[[2]int{folderID, mediaID}]; ok {
		return r, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeFolders) RecordFolderPublicAccess(_ context.Context, counts map[int]int64, _ map[int]time.Time) error {
	if f.recorded == nil {
		f.recorded = map[int]int64{}
	}
	for id, n := range counts {
		f.recorded[id] += n
	}
	return nil
}

type fakeObjects struct{ keys []string }

func (o *fakeObjects) GetManagedObject(_ context.Context, key string) (io.ReadCloser, int64, error) {
	o.keys = append(o.keys, key)
	return io.NopCloser(bytes.NewReader([]byte("PHOTO"))), 5, nil
}

func serveFolder(svc *Service, ctx context.Context, method, target string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Method(http.MethodGet, "/api/fd/{token}", svc.FolderHandler())
	r.Method(http.MethodHead, "/api/fd/{token}", svc.FolderHandler())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, nil).WithContext(ctx))
	return w
}

func folderFixture(t *testing.T) (*Service, *fakeFolders, *fakePresign, *fakeObjects) {
	t.Helper()
	presign := &fakePresign{}
	svc := newTestService(t, &fakeFiles{}, presign)
	folders := &fakeFolders{
		links: map[int]*entity.LibraryFolderLinkTarget{
			10: {FolderId: 10, Name: "lookbook", AccessLevel: entity.LibraryFolderAccessLink, Epoch: 2},
			11: {FolderId: 11, Name: "closed", AccessLevel: entity.LibraryFolderAccessTeam, Epoch: 1},
			12: {FolderId: 12, Name: "revoked", AccessLevel: entity.LibraryFolderAccessLink, Epoch: 1,
				RevokedAt: sql.NullTime{Time: time.Now(), Valid: true}},
			13: {FolderId: 13, Name: "expired", AccessLevel: entity.LibraryFolderAccessLink, Epoch: 1,
				ExpiresAt: sql.NullTime{Time: time.Now().Add(-time.Hour), Valid: true}},
		},
		items: map[int][]entity.LibraryFolderPublicItem{
			10: {
				{Source: entity.LibrarySourceFile, Id: 5, FileName: "brief.pdf", ContentType: "application/pdf", SizeBytes: 100},
				{Source: entity.LibrarySourceMedia, Id: 7, FileName: "look.webp", ContentType: "image/webp", SizeBytes: 5, Path: "sub"},
			},
		},
		files: map[[2]int]*entity.LibraryFileLinkTarget{
			{10, 5}: {FileId: 5, FileName: "brief.pdf", ContentType: "application/pdf", SizeBytes: 100,
				ObjectKey: "files-library/brief.pdf", AccessLevel: entity.LibraryFileAccessTeam,
				PreviewObjectKey: sql.NullString{String: "files-library/brief.preview.webp", Valid: true}},
			{10, 6}: {FileId: 6, FileName: "notes.txt", ContentType: "text/plain", SizeBytes: 3,
				ObjectKey: "files-library/notes.txt", AccessLevel: entity.LibraryFileAccessTeam},
		},
		media: map[[2]int]*entity.LibraryFolderPublicMedia{
			{10, 7}: {Id: 7, FileName: "look.webp", StoredURL: "https://cdn.example/2026/look.webp", SizeBytes: 5,
				ThumbURL: "https://cdn.example/2026/look-thumb.webp"},
			{10, 8}: {Id: 8, FileName: "logo.svg", StoredURL: "https://cdn.example/2026/logo.svg", SizeBytes: 5},
		},
	}
	objects := &fakeObjects{}
	svc.SetFolders(folders, objects)
	return svc, folders, presign, objects
}

func TestFolderLinkListsItems(t *testing.T) {
	svc, folders, _, _ := folderFixture(t)
	url := svc.FolderLinkURLContext(context.Background(), 10, 2)
	if !strings.HasPrefix(url, "https://backend.example/api/fd/") {
		t.Fatalf("url = %q", url)
	}
	w := serveFolder(svc, context.Background(), http.MethodGet, strings.TrimPrefix(url, "https://backend.example"))
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	var body struct {
		FolderName string           `json:"folder_name"`
		Items      []folderItemJSON `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.FolderName != "lookbook" || len(body.Items) != 2 || body.Items[0].Source != "file" ||
		body.Items[1].Source != "media" || body.Items[1].Path != "sub" {
		t.Fatalf("body = %+v", body)
	}
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cache-control = %q", w.Header().Get("Cache-Control"))
	}
	svc.flushStats()
	if folders.recorded[10] != 1 {
		t.Fatalf("recorded = %v", folders.recorded)
	}
}

func TestFolderLinkRefusals(t *testing.T) {
	svc, _, _, _ := folderFixture(t)
	m, _ := patterntoken.NewMinter(testPepper)
	path := func(team int64, scope patterntoken.Scope, id, epoch int) string {
		return "/api/fd/" + m.MintFor(team, scope, int64(id), epoch)
	}
	cases := []struct {
		name, target string
	}{
		{"bad token", "/api/fd/nonsense"},
		{"file scope", path(patterntoken.TeamOne, patterntoken.ScopeFile, 10, 2)},
		{"stale epoch", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 1)},
		{"level team", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 11, 1)},
		{"revoked", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 12, 1)},
		{"expired", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 13, 1)},
		{"no folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 99, 1)},
		{"other team", path(7, patterntoken.ScopeFolder, 10, 2)},
		{"file outside folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?file=16"},
		{"zip with an item", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?zip=1&file=5"},
		{"zip of a closed folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 11, 1) + "?zip=1"},
		{"preview of a file without one", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?file=6&preview=1"},
		{"preview outside folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?file=16&preview=1"},
		{"photo outside folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?media=9"},
		{"bad file id", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?file=x"},
		{"two items", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2) + "?file=5&media=7"},
		{"item of a closed folder", path(patterntoken.TeamOne, patterntoken.ScopeFolder, 11, 1) + "?file=5"},
	}
	for _, c := range cases {
		w := serveFolder(svc, context.Background(), http.MethodGet, c.target)
		if w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != "404 page not found" {
			t.Errorf("%s: code = %d body = %q", c.name, w.Code, w.Body.String())
		}
	}
	// A team-7 token works only in a request bound to team 7.
	ctx := tenant.With(context.Background(), tenant.Team{ID: 7})
	if w := serveFolder(svc, ctx, http.MethodGet, path(patterntoken.TeamOne, patterntoken.ScopeFolder, 10, 2)); w.Code != http.StatusNotFound {
		t.Errorf("team-one token in team 7: code = %d", w.Code)
	}
}

func TestFolderLinkServesFileLikeFileLink(t *testing.T) {
	svc, _, presign, _ := folderFixture(t)
	base := strings.TrimPrefix(svc.FolderLinkURLContext(context.Background(), 10, 2), "https://backend.example")
	w := serveFolder(svc, context.Background(), http.MethodGet, base+"?file=5")
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "files-library/brief.pdf") {
		t.Fatalf("code = %d location = %q", w.Code, w.Header().Get("Location"))
	}
	// The file's own level (team) is not widened and not read: the folder's level decided.
	w = serveFolder(svc, context.Background(), http.MethodGet, base+"?file=5&mode=json&dl=1")
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["file_name"] != "brief.pdf" || body["download"] != true {
		t.Fatalf("json = %s err = %v", w.Body.String(), err)
	}
	// The json answer signs the file, then its preview (always inline): the file's signature decides.
	if n := len(presign.downloads); n < 2 || !presign.downloads[n-2] {
		t.Fatalf("dl=1 must presign the file as attachment: %v", presign.downloads)
	}
}

func TestFolderLinkStreamsPhotos(t *testing.T) {
	svc, _, _, objects := folderFixture(t)
	base := strings.TrimPrefix(svc.FolderLinkURLContext(context.Background(), 10, 2), "https://backend.example")
	w := serveFolder(svc, context.Background(), http.MethodGet, base+"?media=7")
	if w.Code != http.StatusOK || w.Body.String() != "PHOTO" || w.Header().Get("Content-Type") != "image/webp" ||
		!strings.HasPrefix(w.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("code = %d body = %q headers = %v", w.Code, w.Body.String(), w.Header())
	}
	if len(objects.keys) != 1 || objects.keys[0] != "2026/look.webp" {
		t.Fatalf("keys = %v", objects.keys)
	}
	w = serveFolder(svc, context.Background(), http.MethodGet, base+"?media=7&dl=1")
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("dl=1 disposition = %q", w.Header().Get("Content-Disposition"))
	}
	// svg is never inline from this origin.
	w = serveFolder(svc, context.Background(), http.MethodGet, base+"?media=8")
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("svg disposition = %q", w.Header().Get("Content-Disposition"))
	}
	w = serveFolder(svc, context.Background(), http.MethodGet, base+"?media=7&mode=json")
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if u, _ := body["url"].(string); !strings.HasPrefix(u, "https://backend.example/api/fd/") || !strings.Contains(u, "media=7") {
		t.Fatalf("json url = %v", body["url"])
	}
}

func TestFolderLinkZipAll(t *testing.T) {
	svc, folders, _, _ := folderFixture(t)
	base := strings.TrimPrefix(svc.FolderLinkURLContext(context.Background(), 10, 2), "https://backend.example")
	// Without a writer the zip is off: the same bare 404.
	if w := serveFolder(svc, context.Background(), http.MethodGet, base+"?zip=1"); w.Code != http.StatusNotFound {
		t.Fatalf("zip off: code = %d", w.Code)
	}
	z := &fakeZipper{}
	svc.SetFolderZip(z)
	w := serveFolder(svc, context.Background(), http.MethodGet, base+"?zip=1")
	if w.Code != http.StatusOK || w.Body.String() != "ZIP" {
		t.Fatalf("code = %d body = %q", w.Code, w.Body.String())
	}
	if len(folders.zipped) != 1 || folders.zipped[0] != 10 || len(z.snapshots) != 1 ||
		z.snapshots[0].Root.Name != "lookbook" {
		t.Fatalf("zipped = %v snapshots = %+v", folders.zipped, z.snapshots)
	}
}

func TestFolderLinkTilePictures(t *testing.T) {
	svc, _, presign, objects := folderFixture(t)
	base := strings.TrimPrefix(svc.FolderLinkURLContext(context.Background(), 10, 2), "https://backend.example")
	w := serveFolder(svc, context.Background(), http.MethodGet, base+"?file=5&preview=1")
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "brief.preview.webp") || presign.download {
		t.Fatalf("preview: code = %d location = %q download = %v", w.Code, w.Header().Get("Location"), presign.download)
	}
	w = serveFolder(svc, context.Background(), http.MethodGet, base+"?media=7&thumb=1")
	if w.Code != http.StatusOK || len(objects.keys) != 1 || objects.keys[0] != "2026/look-thumb.webp" ||
		!strings.HasPrefix(w.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("thumb: code = %d keys = %v headers = %v", w.Code, objects.keys, w.Header())
	}
	// A photo without a thumbnail falls back to the full size.
	_ = serveFolder(svc, context.Background(), http.MethodGet, base+"?media=8&thumb=1")
	if objects.keys[len(objects.keys)-1] != "2026/logo.svg" {
		t.Fatalf("thumb fallback keys = %v", objects.keys)
	}
}
