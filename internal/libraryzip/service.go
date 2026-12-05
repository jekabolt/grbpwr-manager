package libraryzip

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

const LinkTTL = 10 * time.Minute

type Store interface {
	GetFolderZip(context.Context, int, entity.LibraryFolderZipAccess) (*entity.LibraryFolderZip, error)
}

type Objects interface {
	OpenLibraryObject(context.Context, string) (io.ReadCloser, int64, error)
	GetManagedObject(context.Context, string) (io.ReadCloser, int64, error)
}

type Link struct {
	URL        string
	ExpiresAt  time.Time
	TotalBytes int64
	FileCount  int
}

type Service struct {
	store   Store
	objects Objects
	signer  *Signer
	baseURL string
	now     func() time.Time
}

func New(store Store, objects Objects, secret, baseURL string) (*Service, error) {
	signer, err := NewSigner(secret)
	if err != nil {
		return nil, err
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" {
		return nil, fmt.Errorf("library folder zip base URL is not an absolute origin: %q", baseURL)
	}
	if store == nil || objects == nil {
		return nil, errors.New("library folder zip dependencies are nil")
	}
	return &Service{store: store, objects: objects, signer: signer, baseURL: baseURL, now: time.Now}, nil
}

func branchBits(b entity.LibraryBranches) uint8 {
	var bits uint8
	if b.Media {
		bits |= 1
	}
	if b.Files {
		bits |= 2
	}
	return bits
}

func branchesOf(bits uint8) entity.LibraryBranches {
	return entity.LibraryBranches{Media: bits&1 != 0, Files: bits&2 != 0}
}

func linkTeam(ctx context.Context) int64 {
	if team, ok := tenant.From(ctx); ok {
		return team.ID
	}
	return tenant.TeamOneID
}

func summarize(snapshot *entity.LibraryFolderZip) (int64, int) {
	var total int64
	for _, object := range snapshot.Objects {
		if object.Size > 0 && total <= math.MaxInt64-object.Size {
			total += object.Size
		}
	}
	return total, len(snapshot.Objects)
}

func (s *Service) CreateLink(ctx context.Context, folderID, adminID int, fullAccess bool, branches entity.LibraryBranches) (*Link, error) {
	access := entity.LibraryFolderZipAccess{Branches: branches, AdminId: adminID, FullAccess: fullAccess}
	snapshot, err := s.store.GetFolderZip(ctx, folderID, access)
	if err != nil {
		return nil, err
	}
	expiresAt := s.now().UTC().Add(LinkTTL).Truncate(time.Second)
	token, err := s.signer.Sign(Claims{
		FolderID: folderID, AdminID: adminID, TeamID: linkTeam(ctx),
		Branches: branchBits(branches), FullAccess: fullAccess, Expires: expiresAt.Unix(),
	})
	if err != nil {
		return nil, err
	}
	total, count := summarize(snapshot)
	return &Link{URL: s.baseURL + "/api/lz/" + token, ExpiresAt: expiresAt, TotalBytes: total, FileCount: count}, nil
}

func (s *Service) TokenTeam(token string) (int64, bool) { return s.signer.TokenTeam(token) }

func asciiFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func contentDisposition(name string) string {
	fallback := asciiFilename(name)
	out := `attachment; filename="` + fallback + `"`
	if !utf8.ValidString(name) || len(name) != len([]rune(name)) {
		out += "; filename*=UTF-8''" + url.PathEscape(name)
	}
	return out
}

func (s *Service) open(ctx context.Context, object entity.LibraryFolderZipObject) (io.ReadCloser, int64, error) {
	if object.Source == entity.LibrarySourceFile && !object.StoredURL {
		return s.objects.OpenLibraryObject(ctx, object.Object)
	}
	return bucket.OpenStoredObject(ctx, s.objects, object.Object)
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	claims, err := s.signer.Verify(chi.URLParam(r, "token"), s.now())
	if err != nil {
		if errors.Is(err, ErrTokenExpired) {
			http.Error(w, "expired", http.StatusGone)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if claims.TeamID != linkTeam(r.Context()) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	access := entity.LibraryFolderZipAccess{
		Branches: branchesOf(claims.Branches), AdminId: claims.AdminID, FullAccess: claims.FullAccess,
	}
	snapshot, err := s.store.GetFolderZip(r.Context(), claims.FolderID, access)
	if err != nil {
		if errors.Is(err, entity.ErrFolderNotFound) {
			http.NotFound(w, r)
			return
		}
		slog.Default().ErrorContext(r.Context(), "can't prepare library folder zip", slog.String("err", err.Error()))
		http.Error(w, "failed", http.StatusInternalServerError)
		return
	}
	s.WriteSnapshot(w, r, snapshot)
}

// WriteSnapshot streams snapshot as the ZIP download (headers included). The folder link's
// «download all» (fileaccess, /api/fd/{token}?zip=1) reuses it with the public snapshot, so both
// archives share one layout, naming and _missing.txt behaviour.
func (s *Service) WriteSnapshot(w http.ResponseWriter, r *http.Request, snapshot *entity.LibraryFolderZip) {
	total, _ := summarize(snapshot)
	archiveName := SanitizeName(snapshot.Root.Name, fmt.Sprintf("folder-%d", snapshot.Root.Id)) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(archiveName))
	w.Header().Set("X-Total-Bytes", strconv.FormatInt(total, 10))

	zw := zip.NewWriter(w)
	stamp := time.Now()
	plan := PlanEntries(snapshot)
	for _, folder := range plan.Folders {
		h := &zip.FileHeader{Name: folder.Path, Method: zip.Store, Modified: stamp}
		h.SetMode(0o755 | 0o040000)
		if _, err := zw.CreateHeader(h); err != nil {
			slog.Default().WarnContext(r.Context(), "can't write library folder zip directory", slog.String("err", err.Error()))
			_ = zw.Close()
			return
		}
	}

	buf := make([]byte, 32*1024)
	missing := make([]string, 0)
	for _, planned := range plan.Objects {
		body, _, err := s.open(r.Context(), planned.Object)
		if err != nil {
			missing = append(missing, planned.Path)
			continue
		}
		h := &zip.FileHeader{Name: planned.Path, Method: zip.Store, Modified: stamp}
		entry, err := zw.CreateHeader(h)
		if err != nil {
			_ = body.Close()
			_ = zw.Close()
			return
		}
		_, copyErr := io.CopyBuffer(entry, body, buf)
		closeErr := body.Close()
		if copyErr != nil || closeErr != nil {
			missing = append(missing, planned.Path)
		}
	}
	if len(missing) > 0 {
		entry, err := zw.CreateHeader(&zip.FileHeader{Name: "_missing.txt", Method: zip.Store, Modified: stamp})
		if err == nil {
			_, _ = io.WriteString(entry, strings.Join(missing, "\n")+"\n")
		}
	}
	if err := zw.Close(); err != nil {
		slog.Default().WarnContext(r.Context(), "can't finish library folder zip", slog.String("err", err.Error()))
	}
}
