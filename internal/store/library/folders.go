package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/fileslibrary"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// Folder structure edits (02-DESIGN §2.4).
//
// LOCKING. Every structure edit (Create, Move) opens with lockTree: `SELECT id, parent_id FROM
// library_folder FOR UPDATE` takes every folder row (and, under the store's SERIALIZABLE tx, the gaps
// around them), so tree edits run one at a time. The table is tiny; in exchange the tree checks
// (parent exists, no cycle, depth) run in Go over a snapshot nobody can change underneath them.
// Delete locks only its target: a child can appear under it only through Create or Move, and both of
// those lock the target row too. Item moves take the target folder FOR SHARE, which conflicts with
// Delete's FOR UPDATE, so a move and a delete of the same folder serialize and no item is ever left
// pointing at a deleted folder (the folder columns carry no FK; this ordering is the integrity).
//
// Every error from inside txFunc is returned unchanged or wrapped with %w, so the tx retry on a
// deadlock (1213) and the sentinel mapping in the handler both keep working.

const mysqlErrDupEntry = 1062

// folderCols are the library_folder columns entity.LibraryFolder carries. Named, not *, so the
// STORED parent_key never meets a struct that has no field for it.
const folderCols = `id, parent_id, name, COALESCE(color, '') AS color, COALESCE(system_role, '') AS system_role,
	COALESCE(tech_card_id, 0) AS tech_card_id, access_level, created_by_id, created_at, updated_at`

func isFolderColor(c string) bool {
	switch c {
	case "red", "orange", "yellow", "green", "blue", "purple", "grey":
		return true
	}
	return false
}

// normalizeFolderName trims and validates a folder name: 1–120 runes, valid UTF-8, no '/', no
// control characters. Uniqueness among siblings is left to the DB key (case- and accent-insensitive).
func normalizeFolderName(name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" || !utf8.ValidString(n) || utf8.RuneCountInString(n) > entity.LibraryFolderNameMaxLen {
		return "", entity.ErrFolderNameInvalid
	}
	for _, r := range n {
		if r == '/' || unicode.IsControl(r) {
			return "", entity.ErrFolderNameInvalid
		}
	}
	return n, nil
}

// isDupEntry reports a MySQL duplicate-key error.
func isDupEntry(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == mysqlErrDupEntry
}

// folderTree is the locked snapshot of the whole folder table: id -> parent id (0 = root).
type folderTree map[int]int

type folderEdge struct {
	Id       int           `db:"id"`
	ParentId sql.NullInt64 `db:"parent_id"`
}

// lockTree reads and locks every folder row. Called first in every structure tx.
func lockTree(ctx context.Context, db dependency.DB) (folderTree, error) {
	rows, err := storeutil.QueryListNamed[folderEdge](ctx, db,
		`SELECT id, parent_id FROM library_folder FOR UPDATE`, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to lock library folders: %w", err)
	}
	t := make(folderTree, len(rows))
	for _, r := range rows {
		t[r.Id] = int(r.ParentId.Int64) // NULL -> 0
	}
	return t, nil
}

// depth is the number of folders on the path from the root to id, id included: a root folder is 1,
// "no folder" (0) is 0. A corrupt parent chain longer than the table is cut off instead of looping.
func (t folderTree) depth(id int) int {
	d := 0
	for cur := id; cur != 0 && d <= len(t); cur = t[cur] {
		d++
	}
	return d
}

// isWithin reports whether id is root itself or one of root's descendants.
func (t folderTree) isWithin(id, root int) bool {
	for cur, steps := id, 0; cur != 0 && steps <= len(t); cur, steps = t[cur], steps+1 {
		if cur == root {
			return true
		}
	}
	return false
}

// height is the number of levels of the subtree rooted at id: a folder with no children is 1.
func (t folderTree) height(id int) int {
	children := make(map[int][]int, len(t))
	for c, p := range t {
		children[p] = append(children[p], c)
	}
	var walk func(n, guard int) int
	walk = func(n, guard int) int {
		if guard > len(t) {
			return guard // corrupt (cyclic) data: report "too deep" rather than recurse forever
		}
		h := 1
		for _, c := range children[n] {
			if ch := 1 + walk(c, guard+1); ch > h {
				h = ch
			}
		}
		return h
	}
	return walk(id, 1)
}

// childCount is the number of direct subfolders of id.
func (t folderTree) childCount(id int) int {
	n := 0
	for _, p := range t {
		if p == id {
			n++
		}
	}
	return n
}

func nullID(id int) sql.NullInt64 {
	if id <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(id), Valid: true}
}

type folderTopicRow struct {
	FolderId int `db:"folder_id"`
	TopicId  int `db:"topic_id"`
}

func loadFolderTopics(ctx context.Context, db dependency.DB, folderIDs []int) (map[int][]int, error) {
	out := make(map[int][]int, len(folderIDs))
	if len(folderIDs) == 0 {
		return out, nil
	}
	rows, err := storeutil.QueryListNamed[folderTopicRow](ctx, db,
		`SELECT folder_id, topic_id FROM library_folder_topic WHERE folder_id IN (:ids) ORDER BY folder_id, topic_id`,
		map[string]any{"ids": folderIDs})
	if err != nil {
		return nil, fmt.Errorf("failed to load library folder topics: %w", err)
	}
	for _, r := range rows {
		out[r.FolderId] = append(out[r.FolderId], r.TopicId)
	}
	return out, nil
}

// getFolder reads one folder row; sql.ErrNoRows becomes entity.ErrFolderNotFound.
func getFolder(ctx context.Context, db dependency.DB, id int, lock string) (*entity.LibraryFolder, error) {
	f, err := storeutil.QueryNamedOne[entity.LibraryFolder](ctx, db,
		`SELECT `+folderCols+` FROM library_folder WHERE id = :id `+lock, map[string]any{"id": id})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, entity.ErrFolderNotFound
		}
		return nil, fmt.Errorf("failed to get library folder: %w", err)
	}
	topics, err := loadFolderTopics(ctx, db, []int{id})
	if err != nil {
		return nil, err
	}
	f.TopicIds = topics[id]
	return &f, nil
}

// SetFolderLabels atomically replaces a folder's optional colour and its complete topic set.
func (s *Store) SetFolderLabels(ctx context.Context, id int, color string, topicIDs []int) (*entity.LibraryFolder, error) {
	if color != "" && !isFolderColor(color) {
		return nil, entity.ErrFolderColorInvalid
	}
	unique := make(map[int]struct{}, len(topicIDs))
	for _, topicID := range topicIDs {
		if topicID <= 0 {
			return nil, entity.ErrFolderTopicNotFound
		}
		unique[topicID] = struct{}{}
	}
	normalizedTopicIDs := make([]int, 0, len(unique))
	for topicID := range unique {
		normalizedTopicIDs = append(normalizedTopicIDs, topicID)
	}
	slices.Sort(normalizedTopicIDs)

	var out *entity.LibraryFolder
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		if _, err := getFolder(ctx, db, id, "FOR UPDATE"); err != nil {
			return err
		}
		if len(normalizedTopicIDs) > 0 {
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT id FROM file_topic WHERE id IN (:ids) FOR UPDATE`, map[string]any{"ids": normalizedTopicIDs})
			if err != nil {
				return fmt.Errorf("failed to check library folder topics: %w", err)
			}
			if len(found) != len(normalizedTopicIDs) {
				return entity.ErrFolderTopicNotFound
			}
		}
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE library_folder SET color = :color WHERE id = :id`,
			map[string]any{"id": id, "color": sql.NullString{String: color, Valid: color != ""}}); err != nil {
			return fmt.Errorf("failed to set library folder color: %w", err)
		}
		// Only the tags that change on this folder count as used (the set is replaced whole).
		current, err := storeutil.QueryScalarListNamed[int](ctx, db,
			`SELECT topic_id FROM library_folder_topic WHERE folder_id = :id`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to read library folder topics: %w", err)
		}
		var changed []int
		for _, topicID := range current {
			if !slices.Contains(normalizedTopicIDs, topicID) {
				changed = append(changed, topicID)
			}
		}
		for _, topicID := range normalizedTopicIDs {
			if !slices.Contains(current, topicID) {
				changed = append(changed, topicID)
			}
		}
		if err := fileslibrary.TouchTopics(ctx, db, changed); err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, db,
			`DELETE FROM library_folder_topic WHERE folder_id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to clear library folder topics: %w", err)
		}
		if len(normalizedTopicIDs) > 0 {
			rows := make([][]any, 0, len(normalizedTopicIDs))
			for _, topicID := range normalizedTopicIDs {
				rows = append(rows, []any{id, topicID})
			}
			if err := storeutil.BulkInsertRows(ctx, db, "library_folder_topic", []string{"folder_id", "topic_id"}, rows); err != nil {
				return fmt.Errorf("failed to set library folder topics: %w", err)
			}
		}
		f, err := getFolder(ctx, db, id, "")
		if err != nil {
			return err
		}
		f.ChildCount, err = storeutil.QueryCountNamed(ctx, db,
			`SELECT COUNT(*) FROM library_folder WHERE parent_id = :id`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to count library subfolders: %w", err)
		}
		out = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateFolder makes a folder under parentID (0 = root). createdByID 0 stores NULL.
func (s *Store) CreateFolder(ctx context.Context, parentID int, name string, createdByID int) (*entity.LibraryFolder, error) {
	n, err := normalizeFolderName(name)
	if err != nil {
		return nil, err
	}
	if parentID < 0 {
		return nil, entity.ErrFolderNotFound
	}
	var out *entity.LibraryFolder
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		t, err := lockTree(ctx, rep.DB())
		if err != nil {
			return err
		}
		if parentID > 0 {
			if _, ok := t[parentID]; !ok {
				return entity.ErrFolderNotFound
			}
		}
		if t.depth(parentID)+1 > entity.LibraryFolderMaxDepth {
			return entity.ErrFolderDepth
		}
		id, err := storeutil.ExecNamedLastId(ctx, rep.DB(),
			`INSERT INTO library_folder (parent_id, name, created_by_id) VALUES (:parentId, :name, :createdById)`,
			map[string]any{"parentId": nullID(parentID), "name": n, "createdById": nullID(createdByID)})
		if err != nil {
			if isDupEntry(err) {
				return entity.ErrFolderNameTaken
			}
			return fmt.Errorf("failed to insert library folder: %w", err)
		}
		out, err = getFolder(ctx, rep.DB(), id, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RenameFolder renames a folder; the name stays unique among its siblings. Only the name is checked:
// the tree does not change, so the tree lock is not taken. A held system folder (folders_system.go)
// refuses with entity.ErrFolderSystem.
func (s *Store) RenameFolder(ctx context.Context, id int, name string) (*entity.LibraryFolder, error) {
	n, err := normalizeFolderName(name)
	if err != nil {
		return nil, err
	}
	var out *entity.LibraryFolder
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// Existence first and under a row lock: rows-affected cannot tell "missing" from "same name".
		if _, err := getFolder(ctx, rep.DB(), id, "FOR UPDATE"); err != nil {
			return err
		}
		if err := guardSystemFolder(ctx, rep.DB(), id); err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE library_folder SET name = :name WHERE id = :id`,
			map[string]any{"id": id, "name": n}); err != nil {
			if isDupEntry(err) {
				return entity.ErrFolderNameTaken
			}
			return fmt.Errorf("failed to rename library folder: %w", err)
		}
		f, err := getFolder(ctx, rep.DB(), id, "")
		if err != nil {
			return err
		}
		cc, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM library_folder WHERE parent_id = :id`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to count library subfolders: %w", err)
		}
		f.ChildCount = cc
		out = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MoveFolder moves a folder (with its whole subtree) under newParentID (0 = root). Refused: a
// missing folder or parent (ErrFolderNotFound), a parent inside the moved subtree (ErrFolderCycle),
// a result deeper than LibraryFolderMaxDepth (ErrFolderDepth), a sibling with the same name
// (ErrFolderNameTaken).
func (s *Store) MoveFolder(ctx context.Context, id, newParentID int) (*entity.LibraryFolder, error) {
	if newParentID < 0 {
		return nil, entity.ErrFolderNotFound
	}
	var out *entity.LibraryFolder
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		t, err := lockTree(ctx, rep.DB())
		if err != nil {
			return err
		}
		if _, ok := t[id]; !ok {
			return entity.ErrFolderNotFound
		}
		if newParentID > 0 {
			if _, ok := t[newParentID]; !ok {
				return entity.ErrFolderNotFound
			}
			if t.isWithin(newParentID, id) {
				return entity.ErrFolderCycle
			}
		}
		if t.depth(newParentID)+t.height(id) > entity.LibraryFolderMaxDepth {
			return entity.ErrFolderDepth
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE library_folder SET parent_id = :parentId WHERE id = :id`,
			map[string]any{"id": id, "parentId": nullID(newParentID)}); err != nil {
			if isDupEntry(err) {
				return entity.ErrFolderNameTaken
			}
			return fmt.Errorf("failed to move library folder: %w", err)
		}
		f, err := getFolder(ctx, rep.DB(), id, "")
		if err != nil {
			return err
		}
		f.ChildCount = t.childCount(id)
		out = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteFolder deletes a folder and releases what it held (owner, 04.12: deleting a folder never
// deletes files). Media rows and library files directly in it go back to «unfiled» (NULL folder, not
// the parent: the owner's word), subfolders move up to the deleted folder's parent with their whole
// subtree. Every row is released, visible to the caller or not, so nothing is left pointing at a
// deleted folder. A subfolder whose name is taken under the parent refuses the whole delete
// (ErrFolderNameTaken), nothing changes. A held system folder (folders_system.go) refuses with
// entity.ErrFolderSystem.
//
// The tree lock (as Create/Move) and the folder row FOR UPDATE serialise this against MoveItems,
// which reads the folder FOR SHARE: a move that lands first is released here, one that comes after
// finds no folder.
func (s *Store) DeleteFolder(ctx context.Context, id int) error {
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		t, err := lockTree(ctx, rep.DB())
		if err != nil {
			return err
		}
		if _, err := getFolder(ctx, rep.DB(), id, "FOR UPDATE"); err != nil {
			return err
		}
		if err := guardSystemFolder(ctx, rep.DB(), id); err != nil {
			return err
		}
		args := map[string]any{"id": id, "parentId": nullID(t[id])}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE library_folder SET parent_id = :parentId WHERE parent_id = :id`, args); err != nil {
			if isDupEntry(err) {
				return entity.ErrFolderNameTaken
			}
			return fmt.Errorf("failed to lift library subfolders: %w", err)
		}
		for _, q := range []string{
			`UPDATE media SET lib_folder_id = NULL WHERE lib_folder_id = :id`,
			`UPDATE library_file SET folder_id = NULL, updated_at = updated_at WHERE folder_id = :id`,
		} {
			if err := storeutil.ExecNamed(ctx, rep.DB(), q, args); err != nil {
				return fmt.Errorf("failed to release library folder contents: %w", err)
			}
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM library_folder WHERE id = :id`, args); err != nil {
			return fmt.Errorf("failed to delete library folder: %w", err)
		}
		return nil
	})
}

// MoveItems puts the refs into folderID (0 = out of every folder), all or nothing, and answers the
// number of distinct items moved.
//
// A FILE ref passes only when the file exists AND the caller may see it (fileslibrary's Viewer, the
// one visibility predicate of the repo), checked inside this tx so the check and the write see the
// same rows; a hidden file is indistinguishable from a missing one. Any missing or hidden ref, or a
// missing folder, refuses the whole batch: sql.ErrNoRows for an item, entity.ErrFolderNotFound for
// the folder. Section rights per source are the handler's.
//
// The existing ids are read FOR UPDATE and counted before the UPDATEs: RowsAffected counts changed
// rows only, so an item already in the folder would read as missing.
func (s *Store) MoveItems(ctx context.Context, refs []entity.LibraryRef, folderID int) (int, error) {
	var mediaIDs, fileIDs []int
	seenMedia, seenFile := map[int]bool{}, map[int]bool{}
	for _, r := range refs {
		if r.Id <= 0 {
			return 0, fmt.Errorf("library item id %d: %w", r.Id, sql.ErrNoRows)
		}
		switch r.Source {
		case entity.LibrarySourceMedia:
			if !seenMedia[r.Id] {
				seenMedia[r.Id] = true
				mediaIDs = append(mediaIDs, r.Id)
			}
		case entity.LibrarySourceFile:
			if !seenFile[r.Id] {
				seenFile[r.Id] = true
				fileIDs = append(fileIDs, r.Id)
			}
		default:
			return 0, fmt.Errorf("library item of unknown source: %w", sql.ErrNoRows)
		}
	}
	if folderID < 0 {
		return 0, entity.ErrFolderNotFound
	}
	if len(mediaIDs)+len(fileIDs) == 0 {
		return 0, nil
	}
	var v fileslibrary.Viewer
	if len(fileIDs) > 0 {
		var err error
		if v, err = fileslibrary.ResolveViewer(ctx, s.DB); err != nil {
			return 0, err
		}
	}
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		if folderID > 0 {
			if _, err := getFolder(ctx, db, folderID, "FOR SHARE"); err != nil {
				return err
			}
		}
		if len(mediaIDs) > 0 {
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT id FROM media WHERE id IN (:ids) FOR UPDATE`, map[string]any{"ids": mediaIDs})
			if err != nil {
				return fmt.Errorf("failed to lock media for move: %w", err)
			}
			if len(found) != len(mediaIDs) {
				return fmt.Errorf("media to move: %w", sql.ErrNoRows)
			}
		}
		if len(fileIDs) > 0 {
			params := map[string]any{"ids": fileIDs}
			found, err := storeutil.QueryScalarListNamed[int](ctx, db,
				`SELECT lf.id FROM library_file lf WHERE lf.id IN (:ids) AND `+v.Where("lf", params)+` FOR UPDATE`,
				params)
			if err != nil {
				return fmt.Errorf("failed to lock library files for move: %w", err)
			}
			if len(found) != len(fileIDs) {
				return fmt.Errorf("library files to move: %w", sql.ErrNoRows)
			}
		}
		if len(mediaIDs) > 0 {
			if err := storeutil.ExecNamed(ctx, db,
				`UPDATE media SET lib_folder_id = :folderId WHERE id IN (:ids)`,
				map[string]any{"folderId": nullID(folderID), "ids": mediaIDs}); err != nil {
				return fmt.Errorf("failed to move media: %w", err)
			}
		}
		if len(fileIDs) > 0 {
			// updated_at = updated_at: a move is not an edit of the file.
			if err := storeutil.ExecNamed(ctx, db,
				`UPDATE library_file SET folder_id = :folderId, updated_at = updated_at WHERE id IN (:ids)`,
				map[string]any{"folderId": nullID(folderID), "ids": fileIDs}); err != nil {
				return fmt.Errorf("failed to move library files: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(mediaIDs) + len(fileIDs), nil
}
