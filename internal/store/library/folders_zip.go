package library

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/fileslibrary"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

type folderZipMediaRow struct {
	Id       int    `db:"id"`
	FolderId int    `db:"folder_id"`
	Name     string `db:"name"`
	Object   string `db:"object_ref"`
	Size     int64  `db:"size_bytes"`
}

type folderZipFileRow struct {
	Id        int    `db:"id"`
	FolderId  int    `db:"folder_id"`
	Name      string `db:"name"`
	Object    string `db:"object_ref"`
	Size      int64  `db:"size_bytes"`
	StoredURL string `db:"stored_url"`
}

// GetFolderZip walks one folder subtree and returns the visible objects needed by the streaming
// ZIP route. Files use the repository's one visibility predicate; branch access is decided by the
// admin handler and carried in the signed link.
func (s *Store) GetFolderZip(ctx context.Context, id int, access entity.LibraryFolderZipAccess) (*entity.LibraryFolderZip, error) {
	root, err := getFolder(ctx, s.DB, id, "")
	if err != nil {
		return nil, err
	}
	ids, err := s.folderSubtree(ctx, id)
	if err != nil {
		return nil, err
	}
	folders, err := storeutil.QueryListNamed[entity.LibraryFolder](ctx, s.DB,
		`SELECT `+folderCols+` FROM library_folder WHERE id IN (:ids)
		 ORDER BY IFNULL(parent_id, 0), name, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to read library folder zip tree: %w", err)
	}
	out := &entity.LibraryFolderZip{Root: *root, Folders: folders, Objects: []entity.LibraryFolderZipObject{}}

	if access.Branches.Media {
		rows, err := storeutil.QueryListNamed[folderZipMediaRow](ctx, s.DB, `
			SELECT m.id, m.lib_folder_id AS folder_id, COALESCE(m.lib_file_name, '') AS name,
				m.full_size AS object_ref, COALESCE(m.lib_size_bytes, 0) AS size_bytes
			FROM media m
			WHERE m.lib_folder_id IN (:ids)
			ORDER BY m.lib_folder_id, name, m.id`, map[string]any{"ids": ids})
		if err != nil {
			return nil, fmt.Errorf("failed to read library folder zip media: %w", err)
		}
		for _, row := range rows {
			out.Objects = append(out.Objects, entity.LibraryFolderZipObject{
				Source: entity.LibrarySourceMedia, Id: row.Id, FolderId: row.FolderId,
				Name: row.Name, Object: row.Object, Size: row.Size,
			})
		}
	}

	if access.Branches.Files {
		viewer := fileslibrary.Viewer{AdminID: access.AdminId, FullAccess: access.FullAccess}
		params := map[string]any{"ids": ids}
		rows, err := storeutil.QueryListNamed[folderZipFileRow](ctx, s.DB, `
			SELECT lf.id, lf.folder_id, lf.file_name AS name, lf.object_key AS object_ref,
				lf.size_bytes,
				CASE WHEN lf.source = '`+entity.LibraryFileSourceTechCardPattern+`'
					THEN COALESCE(lf.source_url, '') ELSE '' END AS stored_url
			FROM library_file lf
			WHERE lf.folder_id IN (:ids) AND `+viewer.Where("lf", params)+`
			ORDER BY lf.folder_id, name, lf.id`, params)
		if err != nil {
			return nil, fmt.Errorf("failed to read library folder zip files: %w", err)
		}
		for _, row := range rows {
			obj := entity.LibraryFolderZipObject{
				Source: entity.LibrarySourceFile, Id: row.Id, FolderId: row.FolderId,
				Name: row.Name, Object: row.Object, Size: row.Size,
			}
			if row.StoredURL != "" {
				// A tech card pattern mirror shares the pattern's object: open it by its stored URL.
				obj.Object, obj.StoredURL = row.StoredURL, true
			}
			out.Objects = append(out.Objects, obj)
		}
	}
	return out, nil
}

// GetFolderPublicZip is the snapshot behind a folder link's «download all» (0495 ?zip=1): the same
// subtree and the same items the public listing shows (ListFolderPublicItems) — every photo, and
// only files passing publicFileWhere (no `people` files, no pattern mirrors, so no stored-url files).
func (s *Store) GetFolderPublicZip(ctx context.Context, folderID int) (*entity.LibraryFolderZip, error) {
	root, err := getFolder(ctx, s.DB, folderID, "")
	if err != nil {
		return nil, err
	}
	_, ids, err := s.folderPaths(ctx, folderID)
	if err != nil {
		return nil, err
	}
	folders, err := storeutil.QueryListNamed[entity.LibraryFolder](ctx, s.DB,
		`SELECT `+folderCols+` FROM library_folder WHERE id IN (:ids)
		 ORDER BY IFNULL(parent_id, 0), name, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to read library folder public zip tree: %w", err)
	}
	out := &entity.LibraryFolderZip{Root: *root, Folders: folders, Objects: []entity.LibraryFolderZipObject{}}
	media, err := storeutil.QueryListNamed[folderZipMediaRow](ctx, s.DB, `
		SELECT m.id, m.lib_folder_id AS folder_id, COALESCE(m.lib_file_name, '') AS name,
			m.full_size AS object_ref, COALESCE(m.lib_size_bytes, 0) AS size_bytes
		FROM media m
		WHERE m.lib_folder_id IN (:ids)
		ORDER BY m.lib_folder_id, name, m.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to read library folder public zip photos: %w", err)
	}
	for _, row := range media {
		out.Objects = append(out.Objects, entity.LibraryFolderZipObject{
			Source: entity.LibrarySourceMedia, Id: row.Id, FolderId: row.FolderId,
			Name: row.Name, Object: row.Object, Size: row.Size,
		})
	}
	files, err := storeutil.QueryListNamed[folderZipFileRow](ctx, s.DB, `
		SELECT lf.id, lf.folder_id, lf.file_name AS name, lf.object_key AS object_ref,
			lf.size_bytes, '' AS stored_url
		FROM library_file lf
		WHERE lf.folder_id IN (:ids) AND `+publicFileWhere+`
		ORDER BY lf.folder_id, name, lf.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to read library folder public zip files: %w", err)
	}
	for _, row := range files {
		out.Objects = append(out.Objects, entity.LibraryFolderZipObject{
			Source: entity.LibrarySourceFile, Id: row.Id, FolderId: row.FolderId,
			Name: row.Name, Object: row.Object, Size: row.Size,
		})
	}
	return out, nil
}
