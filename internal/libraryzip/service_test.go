package libraryzip

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

type zipStoreFake struct {
	snapshot *entity.LibraryFolderZip
	accesses []entity.LibraryFolderZipAccess
}

func (f *zipStoreFake) GetFolderZip(_ context.Context, _ int, access entity.LibraryFolderZipAccess) (*entity.LibraryFolderZip, error) {
	f.accesses = append(f.accesses, access)
	return f.snapshot, nil
}

type zipObjectsFake map[string][]byte

func (f zipObjectsFake) open(key string) (io.ReadCloser, int64, error) {
	b, ok := f[key]
	if !ok {
		return nil, 0, errors.New("missing")
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}
func (f zipObjectsFake) OpenLibraryObject(_ context.Context, key string) (io.ReadCloser, int64, error) {
	return f.open(key)
}
func (f zipObjectsFake) GetManagedObject(_ context.Context, raw string) (io.ReadCloser, int64, error) {
	return f.open(raw)
}

func TestServiceStreamsStoreZipAndMissingManifest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	snapshot := &entity.LibraryFolderZip{
		Root:    entity.LibraryFolder{Id: 1, Name: "Łódź"},
		Folders: []entity.LibraryFolder{{Id: 1, Name: "Łódź"}},
		Objects: []entity.LibraryFolderZipObject{
			{Source: entity.LibrarySourceFile, Id: 1, FolderId: 1, Name: "ok.txt", Object: "ok", Size: 2},
			{Source: entity.LibrarySourceFile, Id: 2, FolderId: 1, Name: "gone.txt", Object: "gone", Size: 4},
			{Source: entity.LibrarySourceMedia, Id: 3, FolderId: 1, Name: "photo.jpg", Object: "https://cdn.example/media/photo.jpg", Size: 3},
		},
	}
	store := &zipStoreFake{snapshot: snapshot}
	svc, err := New(store, zipObjectsFake{"ok": []byte("ok"), "media/photo.jpg": []byte("img")}, "secret", "https://backend.example")
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }
	link, err := svc.CreateLink(context.Background(), 1, 7, true, entity.LibraryBranches{Files: true})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(link.URL, "https://backend.example/api/lz/")
	router := chi.NewRouter()
	router.Get("/api/lz/{token}", svc.ServeHTTP)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/lz/"+token, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Total-Bytes") != "9" {
		t.Fatalf("response = %d, headers %v", rec.Code, rec.Header())
	}
	if len(store.accesses) != 2 || store.accesses[1].AdminId != 7 || !store.accesses[1].FullAccess ||
		store.accesses[1].Branches != (entity.LibraryBranches{Files: true}) {
		t.Fatalf("signed access was not replayed: %+v", store.accesses)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "filename*=UTF-8''") {
		t.Fatalf("content disposition = %q", rec.Header().Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 3 || zr.File[0].Name != "ok.txt" || zr.File[0].Method != zip.Store ||
		zr.File[1].Name != "photo.jpg" || zr.File[1].Method != zip.Store || zr.File[2].Name != "_missing.txt" {
		t.Fatalf("zip files = %+v", zr.File)
	}
	r, _ := zr.File[2].Open()
	missing, _ := io.ReadAll(r)
	_ = r.Close()
	if string(missing) != "gone.txt\n" {
		t.Fatalf("missing = %q", missing)
	}

	svc.now = func() time.Time { return link.ExpiresAt }
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/lz/"+token, nil))
	if rec.Code != http.StatusGone {
		t.Fatalf("expired status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/lz/bad", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad status = %d", rec.Code)
	}
}
