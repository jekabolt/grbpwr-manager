package library

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/fileslibrary"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// uniqueIDs dedupes and sorts ids; a non-positive id is refused with notFound (it can name no row).
func uniqueIDs(ids []int, notFound error) ([]int, error) {
	seen := make(map[int]struct{}, len(ids))
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, notFound
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

// LabelItems applies one LabelLibraryItems change: colour and topic DELTAS over files, photos (media)
// and folders, in one transaction, all or nothing. A bulk action has not seen every item's labels, so only the named
// topics are added or removed and SetColor=false keeps every colour.
//
// Every id is checked before anything is written: a file missing or hidden from the caller
// (fileslibrary.Viewer, the same predicate as the other file writes) refuses the whole call with
// entity.ErrLibraryLabelFileNotFound, a missing photo with entity.ErrLibraryLabelMediaNotFound (media
// rows live in the team's own database, so another team's photo is simply missing), a missing folder
// with entity.ErrFolderNotFound, a missing topic
// (added or removed) with entity.ErrFolderTopicNotFound. The existence checks matter because the
// link inserts are INSERT IGNORE, which would swallow a foreign-key miss as "nothing to do".
//
// NewTopics resolve exactly like the file writes (an existing name is the existing topic, otherwise it
// is created) and the answer carries their ids in request order. File link rows are inserted with
// (file_id, topic_id) only, as AssignTopics does: a link that already exists keeps its role; a removed
// link takes its role with it. A photo keeps its labels on its own row (media.lib_color,
// library_media_topic), never on a library file with the same bytes.
func (s *Store) LabelItems(ctx context.Context, c entity.LibraryLabelChange) ([]int, error) {
	if c.SetColor && c.Color != "" && !isFolderColor(c.Color) {
		return nil, entity.ErrFolderColorInvalid
	}
	fileIDs, err := uniqueIDs(c.FileIds, entity.ErrLibraryLabelFileNotFound)
	if err != nil {
		return nil, err
	}
	mediaIDs, err := uniqueIDs(c.MediaIds, entity.ErrLibraryLabelMediaNotFound)
	if err != nil {
		return nil, err
	}
	folderIDs, err := uniqueIDs(c.FolderIds, entity.ErrFolderNotFound)
	if err != nil {
		return nil, err
	}
	addIDs, err := uniqueIDs(c.AddTopicIds, entity.ErrFolderTopicNotFound)
	if err != nil {
		return nil, err
	}
	removeIDs, err := uniqueIDs(c.RemoveTopicIds, entity.ErrFolderTopicNotFound)
	if err != nil {
		return nil, err
	}
	for _, id := range addIDs {
		if slices.Contains(removeIDs, id) {
			return nil, entity.ErrLibraryLabelTopicConflict
		}
	}
	if len(fileIDs) > maxLabelItems || len(mediaIDs) > maxLabelItems || len(folderIDs) > maxLabelItems {
		return nil, fmt.Errorf("%w: at most %d files, photos and folders each per call", entity.ErrLibraryBatchTooLarge, maxLabelItems)
	}
	var v fileslibrary.Viewer
	if len(fileIDs) > 0 {
		if v, err = fileslibrary.ResolveViewer(ctx, s.DB); err != nil {
			return nil, err
		}
	}

	newTopicIDs := make([]int, len(c.NewTopics))
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		if len(fileIDs) > 0 {
			params := map[string]any{"ids": fileIDs}
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT lf.id FROM library_file lf WHERE lf.id IN (:ids) AND `+v.Where("lf", params)+` FOR UPDATE`,
				params)
			if err != nil {
				return fmt.Errorf("failed to lock library files for labels: %w", err)
			}
			if len(found) != len(fileIDs) {
				return entity.ErrLibraryLabelFileNotFound
			}
		}
		if len(mediaIDs) > 0 {
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT id FROM media WHERE id IN (:ids) FOR UPDATE`, map[string]any{"ids": mediaIDs})
			if err != nil {
				return fmt.Errorf("failed to lock media for labels: %w", err)
			}
			if len(found) != len(mediaIDs) {
				return entity.ErrLibraryLabelMediaNotFound
			}
		}
		if len(folderIDs) > 0 {
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT id FROM library_folder WHERE id IN (:ids) FOR UPDATE`, map[string]any{"ids": folderIDs})
			if err != nil {
				return fmt.Errorf("failed to lock library folders for labels: %w", err)
			}
			if len(found) != len(folderIDs) {
				return entity.ErrFolderNotFound
			}
		}
		if named := append(slices.Clone(addIDs), removeIDs...); len(named) > 0 {
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT id FROM file_topic WHERE id IN (:ids) FOR UPDATE`, map[string]any{"ids": named})
			if err != nil {
				return fmt.Errorf("failed to check library label topics: %w", err)
			}
			if len(found) != len(named) {
				return entity.ErrFolderTopicNotFound
			}
		}
		add := slices.Clone(addIDs)
		for i, name := range c.NewTopics {
			name = strings.TrimSpace(name)
			if name == "" {
				return fmt.Errorf("new topic %d: %w", i, entity.ErrFolderTopicNotFound)
			}
			id, err := fileslibrary.UpsertTopic(ctx, db, name)
			if err != nil {
				return fmt.Errorf("failed to resolve topic %q: %w", name, err)
			}
			if slices.Contains(removeIDs, id) {
				return entity.ErrLibraryLabelTopicConflict
			}
			newTopicIDs[i] = id
			if !slices.Contains(add, id) {
				add = append(add, id)
			}
		}

		// Every tag added (named or typed) or removed is a use: it moves to the top of the tag lists.
		if err := fileslibrary.TouchTopics(ctx, db, append(slices.Clone(add), removeIDs...)); err != nil {
			return err
		}
		if c.SetColor {
			color := sql.NullString{String: c.Color, Valid: c.Color != ""}
			if len(fileIDs) > 0 {
				// updated_at = updated_at: a label is not an edit of the file (as a move).
				if err := storeutil.ExecNamed(ctx, db,
					`UPDATE library_file SET color = :color, updated_at = updated_at WHERE id IN (:ids)`,
					map[string]any{"color": color, "ids": fileIDs}); err != nil {
					return fmt.Errorf("failed to set library file color: %w", err)
				}
			}
			if len(mediaIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db,
					`UPDATE media SET lib_color = :color WHERE id IN (:ids)`,
					map[string]any{"color": color, "ids": mediaIDs}); err != nil {
					return fmt.Errorf("failed to set media color: %w", err)
				}
			}
			if len(folderIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db,
					`UPDATE library_folder SET color = :color WHERE id IN (:ids)`,
					map[string]any{"color": color, "ids": folderIDs}); err != nil {
					return fmt.Errorf("failed to set library folder color: %w", err)
				}
			}
		}
		if len(add) > 0 {
			if len(fileIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db, `
					INSERT IGNORE INTO library_file_topic (file_id, topic_id)
					SELECT lf.id, ft.id FROM library_file lf CROSS JOIN file_topic ft
					WHERE lf.id IN (:fileIds) AND ft.id IN (:topicIds)`,
					map[string]any{"fileIds": fileIDs, "topicIds": add}); err != nil {
					return fmt.Errorf("failed to add library file topics: %w", err)
				}
			}
			if len(mediaIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db, `
					INSERT IGNORE INTO library_media_topic (media_id, topic_id)
					SELECT m.id, ft.id FROM media m CROSS JOIN file_topic ft
					WHERE m.id IN (:mediaIds) AND ft.id IN (:topicIds)`,
					map[string]any{"mediaIds": mediaIDs, "topicIds": add}); err != nil {
					return fmt.Errorf("failed to add media topics: %w", err)
				}
			}
			if len(folderIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db, `
					INSERT IGNORE INTO library_folder_topic (folder_id, topic_id)
					SELECT f.id, ft.id FROM library_folder f CROSS JOIN file_topic ft
					WHERE f.id IN (:folderIds) AND ft.id IN (:topicIds)`,
					map[string]any{"folderIds": folderIDs, "topicIds": add}); err != nil {
					return fmt.Errorf("failed to add library folder topics: %w", err)
				}
			}
		}
		if len(removeIDs) > 0 {
			if len(fileIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db,
					`DELETE FROM library_file_topic WHERE file_id IN (:fileIds) AND topic_id IN (:topicIds)`,
					map[string]any{"fileIds": fileIDs, "topicIds": removeIDs}); err != nil {
					return fmt.Errorf("failed to remove library file topics: %w", err)
				}
			}
			if len(mediaIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db,
					`DELETE FROM library_media_topic WHERE media_id IN (:mediaIds) AND topic_id IN (:topicIds)`,
					map[string]any{"mediaIds": mediaIDs, "topicIds": removeIDs}); err != nil {
					return fmt.Errorf("failed to remove media topics: %w", err)
				}
			}
			if len(folderIDs) > 0 {
				if err := storeutil.ExecNamed(ctx, db,
					`DELETE FROM library_folder_topic WHERE folder_id IN (:folderIds) AND topic_id IN (:topicIds)`,
					map[string]any{"folderIds": folderIDs, "topicIds": removeIDs}); err != nil {
					return fmt.Errorf("failed to remove library folder topics: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return newTopicIDs, nil
}

// TouchTopics marks the tags as just used, outside any write (a tag picked as a library filter).
func (s *Store) TouchTopics(ctx context.Context, ids []int) error {
	return fileslibrary.TouchTopics(ctx, s.DB, ids)
}

// maxLabelItems bounds each id list of one LabelItems call (the files library's page cap).
const maxLabelItems = 1000

// mediaTopicRow is one library_media_topic link with its topic.
type mediaTopicRow struct {
	MediaId int `db:"media_id"`
	entity.FileTopic
}

// MediaTopics returns the topics on each of the given photos (library_media_topic), by name. A photo
// without topics is absent from the map.
func (s *Store) MediaTopics(ctx context.Context, ids []int) (map[int][]entity.FileTopic, error) {
	out := map[int][]entity.FileTopic{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := storeutil.QueryListNamed[mediaTopicRow](ctx, s.DB, `
		SELECT lmt.media_id, ft.id, ft.name, ft.description, ft.created_at,
			ft.kind, ft.starts_at, ft.ends_at, ft.archived_at
		FROM library_media_topic lmt
		JOIN file_topic ft ON ft.id = lmt.topic_id
		WHERE lmt.media_id IN (:ids)
		ORDER BY ft.name, ft.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to load media topics: %w", err)
	}
	for _, r := range rows {
		out[r.MediaId] = append(out[r.MediaId], r.FileTopic)
	}
	return out, nil
}
