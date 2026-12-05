package fileaccess

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/patterntoken"
)

// PUBLIC FOLDER LINK (0495): GET|HEAD /api/fd/{token}, scope 'd'.
//
//	/api/fd/{token}                 the listing: {folder_name, items:[{source, id, file_name, content_type, size_bytes, path}]}
//	/api/fd/{token}?file=ID         a library file of the folder, exactly as /api/f/{token} serves it
//	                                (302 to a short-lived presigned url; ?mode=json metadata; ?dl=1 download)
//	/api/fd/{token}?media=ID        a photo of the folder, streamed through this route (?dl=1 download,
//	                                ?mode=json metadata whose url points back here)
//	/api/fd/{token}?file=ID&preview=1  the file's rendered preview image (302, inline); 404 without one
//	/api/fd/{token}?media=ID&thumb=1   the photo's thumbnail, streamed (falls back to the full size)
//	/api/fd/{token}?zip=1           «download all»: one ZIP of exactly what the listing shows
//
// Items are addressed by QUERY PARAMS, not path segments: the tenant edge (tenantbind) reads the token
// from the single segment after /api/fd/, and an extra segment would bind the request to team one.
//
// Every check of the file link applies to the FOLDER (team, scope, level, epoch, revoked, expiry); then
// the item must sit in the folder's subtree NOW (moved out = gone) and pass the store's public-item
// predicate (no `people` files, no pattern mirrors). Every denial is the same bare 404.

// Folders is the narrow slice of dependency.Library the folder route reads.
type Folders interface {
	GetFolderByPublicLink(ctx context.Context, folderID int) (*entity.LibraryFolderLinkTarget, error)
	ListFolderPublicItems(ctx context.Context, folderID int) ([]entity.LibraryFolderPublicItem, error)
	GetFolderPublicZip(ctx context.Context, folderID int) (*entity.LibraryFolderZip, error)
	GetFolderPublicFile(ctx context.Context, folderID, fileID int) (*entity.LibraryFileLinkTarget, error)
	GetFolderPublicMedia(ctx context.Context, folderID, mediaID int) (*entity.LibraryFolderPublicMedia, error)
	RecordFolderPublicAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error
}

// SetFolders turns the folder route on. media opens a photo's stored object (the bucket).
func (s *Service) SetFolders(folders Folders, media bucket.ManagedObjectGetter) {
	if s == nil {
		return
	}
	s.folders = folders
	s.media = media
}

// FolderZipWriter streams a folder snapshot as a ZIP download (libraryzip.Service.WriteSnapshot).
type FolderZipWriter interface {
	WriteSnapshot(w http.ResponseWriter, r *http.Request, snapshot *entity.LibraryFolderZip)
}

// SetFolderZip turns on the folder link's «download all» (?zip=1).
func (s *Service) SetFolderZip(z FolderZipWriter) {
	if s == nil {
		return
	}
	s.zipper = z
}

// FolderLinkURLContext is the public url of a folder of the team in ctx at generation epoch.
func (s *Service) FolderLinkURLContext(ctx context.Context, folderID, epoch int) string {
	if s == nil || folderID <= 0 {
		return ""
	}
	return s.folderLinkURL(patterntoken.LinkTeam(ctx), folderID, epoch)
}

func (s *Service) folderLinkURL(team int64, folderID, epoch int) string {
	return s.baseURL + "/api/fd/" + s.minter.MintFor(team, patterntoken.ScopeFolder, int64(folderID), epoch)
}

// FolderHandler adapts ServeFolder for mounting.
func (s *Service) FolderHandler() http.Handler { return http.HandlerFunc(s.ServeFolder) }

func (s *Service) noteFolderAccess(ctx context.Context, folderID int) {
	s.statsMu.Lock()
	s.folderStats.note(ctx, folderID, time.Now().UTC())
	s.statsMu.Unlock()
}

func (s *Service) flushFolderBatch(b *statsBatch) {
	if s.folders == nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx(context.Background()), 10*time.Second)
	defer cancel()
	if err := s.folders.RecordFolderPublicAccess(ctx, b.count, b.last); err != nil {
		slog.Default().ErrorContext(ctx, "library folder public access stats flush failed",
			slog.String("err", err.Error()))
		s.statsMu.Lock()
		if dropped := s.folderStats.merge(b, maxPendingFiles); dropped > 0 {
			slog.Default().Error("library folder public access stats pending overflow, counters dropped",
				slog.Int("dropped_folders", dropped))
		}
		s.statsMu.Unlock()
	}
}

type folderItemJSON struct {
	Source      string `json:"source"`
	Id          int    `json:"id"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Path        string `json:"path"`
	// Preview: the tile has a picture (a file's rendered preview at ?file=ID&preview=1, a photo's
	// thumbnail at ?media=ID&thumb=1).
	Preview bool `json:"preview"`
}

func sourceName(src entity.LibrarySource) string {
	if src == entity.LibrarySourceMedia {
		return "media"
	}
	return "file"
}

// ServeFolder serves GET|HEAD /api/fd/{token}.
func (s *Service) ServeFolder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := chi.URLParam(r, "token")
	ip := middleware.ClientIPFromRequest(r)

	notFound := func(reason string) {
		level := slog.LevelDebug
		if s.deniedSeq.Add(1)%deniedLogSample == 0 {
			level = slog.LevelInfo
		}
		slog.Default().Log(ctx, level, "library folder link denied",
			slog.String("reason", reason), slog.String("ip", ip),
			slog.String("ua", r.UserAgent()))
		http.NotFound(w, r)
	}

	if s.folders == nil {
		notFound("folder links off")
		return
	}
	if !s.ipLimiter.Allow(ip) {
		notFound("ip rate limited")
		return
	}
	team, scope, id, epoch, err := s.minter.ParseTeam(token)
	if err != nil {
		notFound("bad token")
		return
	}
	if team != patterntoken.LinkTeam(ctx) {
		notFound("team mismatch")
		return
	}
	// Allowlist: only a folder token. A file token's id is a FILE id and must never open a folder.
	if scope != patterntoken.ScopeFolder {
		notFound("wrong token scope")
		return
	}
	q := r.URL.Query()
	fileParam, mediaParam := q.Get("file"), q.Get("media")
	zipAll, preview, thumb := q.Get("zip") == "1", q.Get("preview") == "1", q.Get("thumb") == "1"
	itemKey := "list"
	switch {
	case fileParam != "" && mediaParam != "", zipAll && (fileParam != "" || mediaParam != ""):
		notFound("two items")
		return
	case zipAll:
		itemKey = "zip"
	case fileParam != "" && preview:
		itemKey = "p" + fileParam
	case fileParam != "":
		itemKey = "f" + fileParam
	case mediaParam != "" && thumb:
		itemKey = "t" + mediaParam
	case mediaParam != "":
		itemKey = "m" + mediaParam
	}
	if !s.tokenLimiter.Allow(ip + "|t" + strconv.FormatInt(team, 10) + "|d|" + strconv.Itoa(int(id)) + "|" + itemKey) {
		notFound("token rate limited")
		return
	}
	folderID := int(id)
	row, err := s.folders.GetFolderByPublicLink(ctx, folderID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			notFound("no access row")
		} else {
			slog.Default().ErrorContext(ctx, "library folder link lookup failed", slog.String("err", err.Error()))
			notFound("lookup error")
		}
		return
	}
	switch {
	case row.AccessLevel != entity.LibraryFolderAccessLink:
		notFound("level is not link")
		return
	case row.Epoch != epoch:
		notFound("stale epoch")
		return
	case row.RevokedAt.Valid:
		notFound("revoked")
		return
	case row.ExpiresAt.Valid && time.Now().UTC().After(row.ExpiresAt.Time):
		notFound("expired")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	note := func(ctx context.Context) { s.noteFolderAccess(ctx, folderID) }

	switch {
	case zipAll:
		if s.zipper == nil {
			notFound("zip off")
			return
		}
		snapshot, err := s.folders.GetFolderPublicZip(ctx, folderID)
		if err != nil {
			slog.Default().ErrorContext(ctx, "library folder zip snapshot failed", slog.String("err", err.Error()))
			notFound("zip snapshot error")
			return
		}
		// The ZIP is named after the folder as the page shows it, not the stored row of the moment.
		snapshot.Root.Name = row.Name
		slog.Default().InfoContext(ctx, "library folder link zip",
			slog.Int("folder_id", folderID), slog.String("ip", ip), slog.Int("objects", len(snapshot.Objects)))
		note(ctx)
		s.zipper.WriteSnapshot(w, r, snapshot)
	case fileParam != "":
		fileID, perr := strconv.Atoi(fileParam)
		if perr != nil || fileID <= 0 {
			notFound("bad file id")
			return
		}
		target, err := s.folders.GetFolderPublicFile(ctx, folderID, fileID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				slog.Default().ErrorContext(ctx, "library folder file lookup failed", slog.String("err", err.Error()))
			}
			notFound("file not in folder")
			return
		}
		if preview {
			s.serveFilePreview(w, r, target, notFound)
			return
		}
		s.serveFileTarget(w, r, target, ip, notFound, note)
	case mediaParam != "":
		mediaID, perr := strconv.Atoi(mediaParam)
		if perr != nil || mediaID <= 0 {
			notFound("bad media id")
			return
		}
		m, err := s.folders.GetFolderPublicMedia(ctx, folderID, mediaID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				slog.Default().ErrorContext(ctx, "library folder photo lookup failed", slog.String("err", err.Error()))
			}
			notFound("photo not in folder")
			return
		}
		if thumb && strings.TrimSpace(m.ThumbURL) != "" {
			// The tile picture: the stored thumbnail under the photo's own name; size unknown here.
			t := *m
			t.StoredURL, t.SizeBytes = m.ThumbURL, 0
			m = &t
		}
		s.serveFolderMedia(w, r, token, m, notFound, note)
	default:
		items, err := s.folders.ListFolderPublicItems(ctx, folderID)
		if err != nil {
			slog.Default().ErrorContext(ctx, "library folder listing failed", slog.String("err", err.Error()))
			notFound("listing error")
			return
		}
		out := make([]folderItemJSON, 0, len(items))
		for _, it := range items {
			out = append(out, folderItemJSON{
				Source: sourceName(it.Source), Id: it.Id, FileName: it.FileName,
				ContentType: it.ContentType, SizeBytes: it.SizeBytes, Path: it.Path,
				Preview: it.Source == entity.LibrarySourceMedia || it.HasPreview,
			})
		}
		slog.Default().InfoContext(ctx, "library folder link access",
			slog.Int("folder_id", folderID), slog.String("ip", ip), slog.String("ua", r.UserAgent()))
		note(ctx)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"folder_name": row.Name, "items": out})
	}
}

// serveFolderMedia streams a photo of the folder. Inline only for the library's inline-safe types
// (the bytes come from this origin, so an svg rendered here would run in it): everything else, and
// ?dl=1, is an attachment.
func (s *Service) serveFolderMedia(w http.ResponseWriter, r *http.Request, token string,
	m *entity.LibraryFolderPublicMedia, notFound func(string), note func(ctx context.Context)) {
	ctx := r.Context()
	contentType := entity.MediaContentType(m.FileName, m.StoredURL)
	download := r.URL.Query().Get("dl") == "1" || !dto.IsInlineSafeContentType(contentType)
	if r.URL.Query().Get("mode") == "json" {
		self := s.baseURL + "/api/fd/" + token + "?media=" + strconv.Itoa(m.Id)
		if download {
			self += "&dl=1"
		}
		note(ctx)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":          self,
			"expires_at":   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			"file_name":    m.FileName,
			"content_type": contentType,
			"size_bytes":   m.SizeBytes,
			"download":     download,
		})
		return
	}
	if s.media == nil {
		notFound("no media store")
		return
	}
	body, size, err := bucket.OpenStoredObject(ctx, s.media, m.StoredURL)
	if err != nil {
		slog.Default().ErrorContext(ctx, "library folder photo open failed", slog.String("err", err.Error()))
		notFound("open error")
		return
	}
	defer func() { _ = body.Close() }()
	note(ctx)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	disposition := "inline"
	if download {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", dispositionHeader(disposition, m.FileName))
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, body); err != nil {
		slog.Default().WarnContext(ctx, "library folder photo stream cut", slog.String("err", err.Error()))
	}
}

func dispositionHeader(kind, name string) string {
	var b strings.Builder
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := kind + `; filename="` + b.String() + `"`
	if !utf8.ValidString(name) || len(name) != len([]rune(name)) {
		out += "; filename*=UTF-8''" + url.PathEscape(name)
	}
	return out
}

// serveFilePreview answers a tile picture: 302 to a short-lived inline signature of the file's
// rendered preview. Not counted as an opening of the link (the page draws one per tile).
func (s *Service) serveFilePreview(w http.ResponseWriter, r *http.Request, row *entity.LibraryFileLinkTarget,
	notFound func(string)) {
	key := strings.TrimSpace(row.PreviewObjectKey.String)
	if key == "" {
		notFound("no preview")
		return
	}
	signed, _, err := s.presign.PresignLibraryObjectShortLived(r.Context(), key, false, row.FileName)
	if err != nil {
		slog.Default().WarnContext(r.Context(), "library folder file preview presign failed", slog.String("err", err.Error()))
		notFound("preview presign error")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, signed, http.StatusFound)
}
