package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// A folder shared like a file (0495, folder-share lane). The mechanics are the file link's
// (fileslibrary/access.go): the level lives on the folder row, the link row keeps the epoch, and the
// public route checks BOTH (level on the folder row, epoch / revoked / expiry on the link row).
//
// WHAT THE PUBLIC PAGE LISTS. Every library file and photo in the folder's subtree, read live, minus
// files at level `people` (a folder link never widens a file's own access) and tech card pattern
// mirrors (their object is the pattern's, and a mirror cannot be shared by link on its own either).
// The predicate is ONE fragment (publicFileWhere) used by the listing, the count and the per-file
// read, so a file the page does not list cannot be opened through the folder token either.

const folderPublicAccessColumns = `folder_id, epoch, expires_at, revoked_at, last_access_at, access_count,
	shared_by, shared_at, created_at, updated_at`

// publicFileWhere: a library file the folder link may show (alias lf).
const publicFileWhere = `lf.access_level <> 'people' AND NOT (COALESCE(lf.source, '') = '` +
	entity.LibraryFileSourceTechCardPattern + `' AND COALESCE(lf.source_url, '') <> '')`

func readFolderPublicAccess(ctx context.Context, db dependency.DB, folderID int) (*entity.LibraryFolderPublicAccess, error) {
	row, err := storeutil.QueryNamedOne[entity.LibraryFolderPublicAccess](ctx, db,
		`SELECT `+folderPublicAccessColumns+` FROM library_folder_public_access WHERE folder_id = :id`,
		map[string]any{"id": folderID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read library folder public access: %w", err)
	}
	return &row, nil
}

type folderLevelRow struct {
	Level entity.LibraryFolderAccessLevel `db:"access_level"`
}

func readFolderLevel(ctx context.Context, db dependency.DB, folderID int, lock string) (entity.LibraryFolderAccessLevel, error) {
	row, err := storeutil.QueryNamedOne[folderLevelRow](ctx, db,
		`SELECT access_level FROM library_folder WHERE id = :id `+lock, map[string]any{"id": folderID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", entity.ErrFolderNotFound
		}
		return "", fmt.Errorf("failed to read library folder access level: %w", err)
	}
	return row.Level, nil
}

func (s *Store) readFolderAccess(ctx context.Context, db dependency.DB, folderID int) (*entity.LibraryFolderAccess, error) {
	level, err := readFolderLevel(ctx, db, folderID, "")
	if err != nil {
		return nil, err
	}
	link, err := readFolderPublicAccess(ctx, db, folderID)
	if err != nil {
		return nil, err
	}
	return &entity.LibraryFolderAccess{FolderId: folderID, Level: level, Link: link}, nil
}

// GetFolder reads one folder (entity.ErrFolderNotFound when missing).
func (s *Store) GetFolder(ctx context.Context, id int) (*entity.LibraryFolder, error) {
	return getFolder(ctx, s.DB, id, "")
}

// GetFolderAccess returns the folder's level and link row (entity.ErrFolderNotFound when missing).
func (s *Store) GetFolderAccess(ctx context.Context, folderID int) (*entity.LibraryFolderAccess, error) {
	return s.readFolderAccess(ctx, s.DB, folderID)
}

// SetFolderAccess sets the level. Leaving `link` stamps revoked_at; coming back to `link` bumps the
// epoch (a link handed out earlier never comes back to life); a TTL change on a live link keeps it.
func (s *Store) SetFolderAccess(ctx context.Context, folderID int, level entity.LibraryFolderAccessLevel, ttlHours int, actor string) (*entity.LibraryFolderAccess, error) {
	if level != entity.LibraryFolderAccessTeam && level != entity.LibraryFolderAccessLink {
		return nil, fmt.Errorf("unknown library folder access level %q", level)
	}
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		before, err := readFolderLevel(ctx, db, folderID, "FOR UPDATE")
		if err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE library_folder SET access_level = :level WHERE id = :id`,
			map[string]any{"id": folderID, "level": string(level)}); err != nil {
			return fmt.Errorf("failed to set library folder access level: %w", err)
		}
		if level == entity.LibraryFolderAccessLink {
			var expires sql.NullTime
			if ttlHours > 0 {
				expires = sql.NullTime{Time: time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour), Valid: true}
			}
			bump, reshared := 0, 0
			if before != entity.LibraryFolderAccessLink {
				bump, reshared = 1, 1
			}
			if err := storeutil.ExecNamed(ctx, db, `
				INSERT INTO library_folder_public_access (folder_id, expires_at, shared_by, shared_at)
				VALUES (:id, :expires, :actor, NOW())
				ON DUPLICATE KEY UPDATE expires_at = VALUES(expires_at), revoked_at = NULL,
					epoch = epoch + :bump,
					shared_by = IF(:reshared = 1, VALUES(shared_by), shared_by),
					shared_at = IF(:reshared = 1, NOW(), shared_at)`,
				map[string]any{"id": folderID, "expires": expires, "actor": actor, "bump": bump, "reshared": reshared}); err != nil {
				return fmt.Errorf("failed to upsert library folder public access: %w", err)
			}
		} else if before == entity.LibraryFolderAccessLink {
			if err := storeutil.ExecNamed(ctx, db,
				`UPDATE library_folder_public_access SET revoked_at = NOW() WHERE folder_id = :id AND revoked_at IS NULL`,
				map[string]any{"id": folderID}); err != nil {
				return fmt.Errorf("failed to revoke library folder public link: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.readFolderAccess(ctx, s.DB, folderID)
}

// RotateFolderLink bumps the epoch in one statement: every folder token minted so far dies at once.
// revoked_at is left as it is (only a return to `link` clears it), as for files.
func (s *Store) RotateFolderLink(ctx context.Context, folderID int) (*entity.LibraryFolderPublicAccess, error) {
	var out *entity.LibraryFolderPublicAccess
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		if _, err := readFolderLevel(ctx, db, folderID, "FOR UPDATE"); err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, db, `
			INSERT INTO library_folder_public_access (folder_id) VALUES (:id)
			ON DUPLICATE KEY UPDATE epoch = epoch + 1`, map[string]any{"id": folderID}); err != nil {
			return fmt.Errorf("failed to rotate library folder link: %w", err)
		}
		row, err := readFolderPublicAccess(ctx, db, folderID)
		if err != nil {
			return err
		}
		if row == nil {
			return entity.ErrFolderNotFound
		}
		out = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListSharedFolders returns every folder at level `link` with its link row and the number of items
// its public page lists right now.
func (s *Store) ListSharedFolders(ctx context.Context) ([]entity.SharedLibraryFolder, error) {
	folders, err := storeutil.QueryListNamed[entity.LibraryFolder](ctx, s.DB,
		`SELECT `+folderCols+` FROM library_folder WHERE access_level = 'link' ORDER BY name, id`, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list shared library folders: %w", err)
	}
	out := make([]entity.SharedLibraryFolder, 0, len(folders))
	for _, f := range folders {
		link, err := readFolderPublicAccess(ctx, s.DB, f.Id)
		if err != nil {
			return nil, err
		}
		if link == nil {
			continue
		}
		items, err := s.ListFolderPublicItems(ctx, f.Id)
		if err != nil {
			return nil, err
		}
		out = append(out, entity.SharedLibraryFolder{Folder: f, Link: *link, FileCount: len(items)})
	}
	return out, nil
}

// GetFolderByPublicLink is the narrow read behind /api/fd/{token}: the folder's level and the link
// row's kill switches. sql.ErrNoRows untouched when either row is missing.
func (s *Store) GetFolderByPublicLink(ctx context.Context, folderID int) (*entity.LibraryFolderLinkTarget, error) {
	row, err := storeutil.QueryNamedOne[entity.LibraryFolderLinkTarget](ctx, s.DB, `
		SELECT f.id, f.name, f.access_level, pa.epoch, pa.expires_at, pa.revoked_at
		FROM library_folder f
		JOIN library_folder_public_access pa ON pa.folder_id = f.id
		WHERE f.id = :id`, map[string]any{"id": folderID})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

type publicFolderNode struct {
	Id       int           `db:"id"`
	ParentId sql.NullInt64 `db:"parent_id"`
	Name     string        `db:"name"`
}

// folderPaths maps every folder of root's subtree to its path relative to root ("" for root).
func (s *Store) folderPaths(ctx context.Context, root int) (map[int]string, []int, error) {
	rows, err := storeutil.QueryListNamed[publicFolderNode](ctx, s.DB,
		"SELECT id, parent_id, name FROM library_folder", nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read library folders: %w", err)
	}
	children := map[int][]publicFolderNode{}
	for _, r := range rows {
		if r.ParentId.Valid {
			p := int(r.ParentId.Int64)
			children[p] = append(children[p], r)
		}
	}
	paths := map[int]string{root: ""}
	ids := []int{root}
	for i := 0; i < len(ids); i++ {
		for _, c := range children[ids[i]] {
			if _, seen := paths[c.Id]; seen {
				continue
			}
			paths[c.Id] = path.Join(paths[ids[i]], strings.ReplaceAll(c.Name, "/", "_"))
			ids = append(ids, c.Id)
		}
	}
	return paths, ids, nil
}

type publicFileRow struct {
	Id          int    `db:"id"`
	FolderId    int    `db:"folder_id"`
	FileName    string `db:"file_name"`
	ContentType string `db:"content_type"`
	SizeBytes   int64  `db:"size_bytes"`
	HasPreview  bool   `db:"has_preview"`
}

type publicMediaRow struct {
	Id        int    `db:"id"`
	FolderId  int    `db:"folder_id"`
	FileName  string `db:"name"`
	StoredURL string `db:"full_size"`
	SizeBytes int64  `db:"size_bytes"`
}

// MediaFileName is the name a photo is shown and downloaded under: its library name, else the last
// segment of its stored url.
func MediaFileName(name, storedURL string) string {
	if n := strings.TrimSpace(name); n != "" {
		return n
	}
	u := storedURL
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if i := strings.LastIndex(u, "/"); i >= 0 {
		u = u[i+1:]
	}
	if u == "" {
		return "photo"
	}
	return u
}

// ListFolderPublicItems lists what the public page of the folder shows: files first, then photos,
// each ordered by subfolder path and name.
func (s *Store) ListFolderPublicItems(ctx context.Context, folderID int) ([]entity.LibraryFolderPublicItem, error) {
	paths, ids, err := s.folderPaths(ctx, folderID)
	if err != nil {
		return nil, err
	}
	files, err := storeutil.QueryListNamed[publicFileRow](ctx, s.DB, `
		SELECT lf.id, lf.folder_id, lf.file_name, lf.content_type, lf.size_bytes,
			(COALESCE(lf.preview_object_key, '') <> '') AS has_preview
		FROM library_file lf
		WHERE lf.folder_id IN (:ids) AND `+publicFileWhere+`
		ORDER BY lf.folder_id, lf.file_name, lf.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to list library folder public files: %w", err)
	}
	media, err := storeutil.QueryListNamed[publicMediaRow](ctx, s.DB, `
		SELECT m.id, m.lib_folder_id AS folder_id, COALESCE(m.lib_file_name, '') AS name,
			m.full_size, COALESCE(m.lib_size_bytes, 0) AS size_bytes
		FROM media m
		WHERE m.lib_folder_id IN (:ids)
		ORDER BY m.lib_folder_id, name, m.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to list library folder public photos: %w", err)
	}
	out := make([]entity.LibraryFolderPublicItem, 0, len(files)+len(media))
	for _, f := range files {
		out = append(out, entity.LibraryFolderPublicItem{
			Source: entity.LibrarySourceFile, Id: f.Id, FileName: f.FileName,
			ContentType: f.ContentType, SizeBytes: f.SizeBytes, Path: paths[f.FolderId],
			HasPreview: f.HasPreview,
		})
	}
	for _, m := range media {
		name := MediaFileName(m.FileName, m.StoredURL)
		out = append(out, entity.LibraryFolderPublicItem{
			Source: entity.LibrarySourceMedia, Id: m.Id, FileName: name,
			ContentType: entity.MediaContentType(name, m.StoredURL), SizeBytes: m.SizeBytes,
			Path: paths[m.FolderId],
		})
	}
	sortPublicItems(out)
	return out, nil
}

// sortPublicItems orders the page: root items first, then subfolders by path; by name inside each.
func sortPublicItems(items []entity.LibraryFolderPublicItem) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if la, lb := strings.ToLower(a.FileName), strings.ToLower(b.FileName); la != lb {
			return la < lb
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Id < b.Id
	})
}

// GetFolderPublicFile resolves a file through a folder link: it must sit in the folder's subtree and
// pass publicFileWhere. sql.ErrNoRows otherwise. AccessLevel in the answer is the file's own; the
// folder route does not read it (the folder's level was checked first).
func (s *Store) GetFolderPublicFile(ctx context.Context, folderID, fileID int) (*entity.LibraryFileLinkTarget, error) {
	_, ids, err := s.folderPaths(ctx, folderID)
	if err != nil {
		return nil, err
	}
	row, err := storeutil.QueryNamedOne[entity.LibraryFileLinkTarget](ctx, s.DB, `
		SELECT lf.id, lf.file_name, lf.content_type, lf.size_bytes, lf.object_key,
		       lf.preview_object_key, lf.access_level, 0 AS epoch, NULL AS expires_at, NULL AS revoked_at
		FROM library_file lf
		WHERE lf.id = :fid AND lf.folder_id IN (:ids) AND `+publicFileWhere,
		map[string]any{"fid": fileID, "ids": ids})
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetFolderPublicMedia resolves a photo through a folder link (subtree only). sql.ErrNoRows otherwise.
func (s *Store) GetFolderPublicMedia(ctx context.Context, folderID, mediaID int) (*entity.LibraryFolderPublicMedia, error) {
	_, ids, err := s.folderPaths(ctx, folderID)
	if err != nil {
		return nil, err
	}
	row, err := storeutil.QueryNamedOne[entity.LibraryFolderPublicMedia](ctx, s.DB, `
		SELECT m.id, COALESCE(m.lib_file_name, '') AS name, m.full_size,
			COALESCE(m.lib_size_bytes, 0) AS size_bytes, COALESCE(m.thumbnail, '') AS thumbnail
		FROM media m
		WHERE m.id = :mid AND m.lib_folder_id IN (:ids)`,
		map[string]any{"mid": mediaID, "ids": ids})
	if err != nil {
		return nil, err
	}
	row.FileName = MediaFileName(row.FileName, row.StoredURL)
	return &row, nil
}

// RecordFolderPublicAccess folds a batch of folder page hits into the link rows (best effort).
func (s *Store) RecordFolderPublicAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error {
	var firstErr error
	for id, n := range counts {
		if n <= 0 {
			continue
		}
		query := `UPDATE library_folder_public_access
			SET access_count = access_count + :n, last_access_at = :last WHERE folder_id = :id`
		params := map[string]any{"id": id, "n": n, "last": last[id]}
		if t, ok := last[id]; !ok || t.IsZero() {
			query = `UPDATE library_folder_public_access SET access_count = access_count + :n WHERE folder_id = :id`
			params = map[string]any{"id": id, "n": n}
		}
		if err := storeutil.ExecNamed(ctx, s.DB, query, params); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to record library folder public access: %w", err)
		}
	}
	return firstErr
}
