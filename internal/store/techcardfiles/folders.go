package techcardfiles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// maxNameTries bounds the «name (n)» search; a sibling list that long is not a real tree.
const maxNameTries = 500

const mysqlErrDupEntry = 1062

func isDupEntry(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == mysqlErrDupEntry
}

// folderRow is one library_folder row with its system marks.
type folderRow struct {
	Id       int            `db:"id"`
	ParentId sql.NullInt64  `db:"parent_id"`
	Name     string         `db:"name"`
	Role     string         `db:"role"`
	Card     int            `db:"card"`
	Fitting  int            `db:"fitting"`
	Key      sql.NullString `db:"skey"`
}

func (r *folderRow) parent() int {
	if r.ParentId.Valid {
		return int(r.ParentId.Int64)
	}
	return 0
}

// tree is the locked snapshot of every folder, kept in step with this transaction's own writes.
type tree struct {
	byID map[int]*folderRow
}

// lockFolders reads and locks every folder row — the same whole-table lock the library's structure
// writes take (store/library lockTree), so filing serialises with them and with other filings.
func lockFolders(ctx context.Context, db dependency.DB) (*tree, error) {
	rows, err := storeutil.QueryListNamed[folderRow](ctx, db, `
		SELECT id, parent_id, name, COALESCE(system_role, '') AS role, COALESCE(tech_card_id, 0) AS card,
			COALESCE(fitting_id, 0) AS fitting, system_key AS skey
		FROM library_folder ORDER BY id FOR UPDATE`, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("failed to lock library folders: %w", err)
	}
	t := &tree{byID: make(map[int]*folderRow, len(rows))}
	for i := range rows {
		r := rows[i]
		t.byID[r.Id] = &r
	}
	return t, nil
}

// depth is the folder's level: 0 for the root, 1 for a top-level folder.
func (t *tree) depth(id int) int {
	d := 0
	for seen := 0; id != 0 && seen <= len(t.byID); seen++ {
		r, ok := t.byID[id]
		if !ok {
			break
		}
		d++
		id = r.parent()
	}
	return d
}

// height is the number of levels in the subtree under and including id.
func (t *tree) height(id int) int {
	h := 0
	for _, r := range t.byID {
		if r.parent() == id && r.Id != id {
			if ch := t.height(r.Id); ch > h {
				h = ch
			}
		}
	}
	return h + 1
}

// taken reports whether a sibling under parent other than self already has name. The DB key is
// case- and accent-insensitive; this check is case-insensitive and the duplicate-key error is the
// backstop for the rest.
func (t *tree) taken(parent int, name string, self int) bool {
	for _, r := range t.byID {
		if r.Id != self && r.parent() == parent && strings.EqualFold(r.Name, name) {
			return true
		}
	}
	return false
}

// find returns the lowest-id folder matching keep, nil when none does.
func (t *tree) find(keep func(*folderRow) bool) *folderRow {
	var out *folderRow
	for _, r := range t.byID {
		if keep(r) && (out == nil || r.Id < out.Id) {
			out = r
		}
	}
	return out
}

// filer ensures one card's folders inside the filing transaction.
type filer struct {
	db     dependency.DB
	tree   *tree
	card   cardRow
	counts *entity.TechCardFilingCounts
}

// create inserts a system folder under parent with the first free name candidate of base. A folder
// that would exceed the depth limit is not created (nil, nil): its files simply stay unfiled.
func (f *filer) create(ctx context.Context, parent int, base, role string, card, fitting int, key sql.NullString) (*folderRow, error) {
	if f.tree.depth(parent)+1 > entity.LibraryFolderMaxDepth {
		return nil, nil
	}
	for n := 1; n <= maxNameTries; n++ {
		name := entity.LibraryFolderNameCandidate(base, n)
		if f.tree.taken(parent, name, 0) {
			continue
		}
		id, err := storeutil.ExecNamedLastId(ctx, f.db, `
			INSERT INTO library_folder (parent_id, name, system_role, tech_card_id, fitting_id, system_key)
			VALUES (:parentId, :name, :role, :card, :fitting, :key)`,
			map[string]any{
				"parentId": nullInt(parent), "name": name, "role": role,
				"card": nullInt(card), "fitting": nullInt(fitting), "key": key,
			})
		if err != nil {
			if isDupEntry(err) {
				continue
			}
			return nil, fmt.Errorf("failed to create %s folder: %w", role, err)
		}
		r := &folderRow{
			Id: id, ParentId: nullInt(parent), Name: name, Role: role, Card: card, Fitting: fitting, Key: key,
		}
		f.tree.byID[id] = r
		f.counts.FoldersCreated++
		return r, nil
	}
	return nil, fmt.Errorf("no free name for a %s folder", role)
}

// ensureName gives r the lowest free name candidate of base among its current siblings, keeping
// the name it has when that one is the lowest free.
func (f *filer) ensureName(ctx context.Context, r *folderRow, base string) error {
	parent := r.parent()
	for n := 1; n <= maxNameTries; n++ {
		name := entity.LibraryFolderNameCandidate(base, n)
		if name == r.Name {
			return nil
		}
		if f.tree.taken(parent, name, r.Id) {
			continue
		}
		if err := storeutil.ExecNamed(ctx, f.db,
			`UPDATE library_folder SET name = :name WHERE id = :id`,
			map[string]any{"id": r.Id, "name": name}); err != nil {
			if isDupEntry(err) {
				continue
			}
			return fmt.Errorf("failed to rename %s folder: %w", r.Role, err)
		}
		r.Name = name
		return nil
	}
	return fmt.Errorf("no free name for a %s folder", r.Role)
}

// moveUnder moves r (with its subtree) under parent with the first free name candidate of base.
// Left where it is when the move would exceed the depth limit.
func (f *filer) moveUnder(ctx context.Context, r *folderRow, parent int, base string) error {
	if f.tree.depth(parent)+f.tree.height(r.Id) > entity.LibraryFolderMaxDepth {
		return nil
	}
	for n := 1; n <= maxNameTries; n++ {
		name := entity.LibraryFolderNameCandidate(base, n)
		if f.tree.taken(parent, name, r.Id) {
			continue
		}
		if err := storeutil.ExecNamed(ctx, f.db,
			`UPDATE library_folder SET parent_id = :parentId, name = :name WHERE id = :id`,
			map[string]any{"id": r.Id, "parentId": nullInt(parent), "name": name}); err != nil {
			if isDupEntry(err) {
				continue
			}
			return fmt.Errorf("failed to move %s folder: %w", r.Role, err)
		}
		r.ParentId, r.Name = nullInt(parent), name
		return nil
	}
	return fmt.Errorf("no free name for a %s folder", r.Role)
}

// ensureCollection finds the collection folder of key (by role and key, wherever a person moved
// it) or creates it at the root.
func (f *filer) ensureCollection(ctx context.Context, key string) (*folderRow, error) {
	base := entity.TechCardCollectionFolderName(key)
	r := f.tree.find(func(r *folderRow) bool {
		return r.Role == entity.LibraryFolderRoleCollection && r.Key.Valid && r.Key.String == key
	})
	if r != nil {
		return r, f.ensureName(ctx, r, base)
	}
	return f.create(ctx, 0, base, entity.LibraryFolderRoleCollection, 0, 0, sql.NullString{String: key, Valid: true})
}

// setKey records the collection key an item folder is filed under.
func (f *filer) setKey(ctx context.Context, r *folderRow, key string) error {
	if err := storeutil.ExecNamed(ctx, f.db, `UPDATE library_folder SET system_key = :key WHERE id = :id`,
		map[string]any{"id": r.Id, "key": key}); err != nil {
		return fmt.Errorf("failed to record collection of %s folder: %w", r.Role, err)
	}
	r.Key = sql.NullString{String: key, Valid: true}
	return nil
}

// cardFolders are the folders one card files into: by role, and the fitting folders by fitting id.
type cardFolders struct {
	byRole    map[string]*folderRow
	byFitting map[int]*folderRow
}

// ensureFolders makes the card's skeleton true: the item folder under its collection folder, the
// five subfolders, one folder per fitting. Existing folders are found by their marks and renamed
// to the card's current names. The item folder remembers the collection key it was filed under
// (system_key): only when the card's collection changes does it follow, and only while it still
// sits in a collection folder. A folder a person moved anywhere else — another collection folder
// included — stays where they put it.
func (f *filer) ensureFolders(ctx context.Context, fittings []fittingRow) (cardFolders, error) {
	out := cardFolders{byRole: map[string]*folderRow{}, byFitting: map[int]*folderRow{}}
	cardID, key := f.card.Id, f.card.key()
	itemBase := entity.TechCardItemFolderName(f.card.StyleNumber, f.card.Name)

	if err := f.releaseGoneFittings(ctx, fittings); err != nil {
		return out, err
	}

	item := f.tree.find(func(r *folderRow) bool { return r.Role == entity.LibraryFolderRoleItem && r.Card == cardID })
	if item == nil {
		coll, err := f.ensureCollection(ctx, key)
		if err != nil || coll == nil {
			return out, err
		}
		if item, err = f.create(ctx, coll.Id, itemBase, entity.LibraryFolderRoleItem, cardID, 0,
			sql.NullString{String: key, Valid: true}); err != nil {
			return out, err
		}
	} else {
		moved := false
		if !item.Key.Valid || item.Key.String != key {
			parent := f.tree.byID[item.parent()]
			if parent != nil && parent.Role == entity.LibraryFolderRoleCollection && (!parent.Key.Valid || parent.Key.String != key) {
				coll, err := f.ensureCollection(ctx, key)
				if err != nil {
					return out, err
				}
				if coll != nil {
					before := item.parent()
					if err := f.moveUnder(ctx, item, coll.Id, itemBase); err != nil {
						return out, err
					}
					moved = item.parent() != before
				}
			}
			if err := f.setKey(ctx, item, key); err != nil {
				return out, err
			}
		}
		if !moved {
			if err := f.ensureName(ctx, item, itemBase); err != nil {
				return out, err
			}
		}
	}
	if item != nil {
		out.byRole[entity.LibraryFolderRoleItem] = item
	}

	for _, role := range entity.TechCardFileSubfolderRoles() {
		r := f.tree.find(func(r *folderRow) bool { return r.Role == role && r.Card == cardID })
		var err error
		switch {
		case r != nil:
			err = f.ensureName(ctx, r, role)
		case item != nil:
			r, err = f.create(ctx, item.Id, role, role, cardID, 0, sql.NullString{})
		}
		if err != nil {
			return out, err
		}
		if r != nil {
			out.byRole[role] = r
		}
	}

	parent := out.byRole[entity.LibraryFolderRoleFittings]
	for _, ft := range fittings {
		base := entity.TechCardFittingFolderName(ft.Date)
		r := f.tree.find(func(r *folderRow) bool {
			return r.Role == entity.LibraryFolderRoleFitting && r.Card == cardID && r.Fitting == ft.Id
		})
		var err error
		switch {
		case r != nil:
			err = f.ensureName(ctx, r, base)
		case parent != nil:
			r, err = f.create(ctx, parent.Id, base, entity.LibraryFolderRoleFitting, cardID, ft.Id, sql.NullString{})
		}
		if err != nil {
			return out, err
		}
		if r != nil {
			out.byFitting[ft.Id] = r
		}
	}
	return out, nil
}

// releaseGoneFittings turns the folder of a fitting that is no longer this card's (deleted, or moved
// to another card) into an ordinary folder: its files stay, the server stops keeping it.
func (f *filer) releaseGoneFittings(ctx context.Context, fittings []fittingRow) error {
	live := make(map[int]bool, len(fittings))
	for _, ft := range fittings {
		live[ft.Id] = true
	}
	for _, r := range f.tree.byID {
		if r.Role != entity.LibraryFolderRoleFitting || r.Card != f.card.Id || live[r.Fitting] {
			continue
		}
		if err := releaseFolder(ctx, f.db, r.Id); err != nil {
			return err
		}
		r.Role, r.Card, r.Fitting, r.Key = "", 0, 0, sql.NullString{}
	}
	return nil
}

// releaseFolder clears a folder's system marks: from now on it is an ordinary folder.
func releaseFolder(ctx context.Context, db dependency.DB, id int) error {
	if err := storeutil.ExecNamed(ctx, db, `
		UPDATE library_folder SET system_role = NULL, tech_card_id = NULL, fitting_id = NULL, system_key = NULL
		WHERE id = :id`, map[string]any{"id": id}); err != nil {
		return fmt.Errorf("failed to release library folder: %w", err)
	}
	return nil
}

// releaseOrphanFolders turns the folders of tech cards that no longer exist into ordinary folders
// (the card delete does this in its own transaction; this repairs anything older).
func releaseOrphanFolders(ctx context.Context, db dependency.DB) error {
	if err := storeutil.ExecNamed(ctx, db, `
		UPDATE library_folder SET system_role = NULL, tech_card_id = NULL, fitting_id = NULL, system_key = NULL
		WHERE tech_card_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM tech_card tc WHERE tc.id = library_folder.tech_card_id)`,
		map[string]any{}); err != nil {
		return fmt.Errorf("failed to release orphan library folders: %w", err)
	}
	return nil
}

func nullInt(v int) sql.NullInt64 {
	if v <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(v), Valid: true}
}
