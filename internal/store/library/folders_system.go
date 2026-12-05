package library

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// System folders (0492, store/techcardfiles) are ordinary library_folder rows the server keeps for a
// tech card's files. A person may move them, colour and tag them and put their own files in them;
// renaming and deleting are refused (entity.ErrFolderSystem) only while what the folder stands for
// still exists:
//   - an item folder and its subfolders: the card;
//   - a fitting folder: the fitting, still on that card;
//   - a collection folder: at least one ordinary card in that collection.
//
// A deleted card clears its folders' marks (store/techcard), so they become ordinary folders.

// systemKeyPattern is bound, never spelled in SQL (its ':' would read as a bind name).
const (
	systemKeyPatternParam = "systemKeyPattern"
	systemKeyPattern      = entity.TechCardSystemKeyPrefix + "%"
)

type systemFolderMarks struct {
	Role    string `db:"role"`
	Card    int    `db:"card"`
	Fitting int    `db:"fitting"`
	Key     string `db:"skey"`
}

// guardSystemFolder returns entity.ErrFolderSystem when folder id is a system folder that is still
// held (see above). It reads inside the caller's transaction, after the caller locked the folder.
func guardSystemFolder(ctx context.Context, db dependency.DB, id int) error {
	held, err := systemFolderHeld(ctx, db, id)
	if err != nil {
		return err
	}
	if held {
		return entity.ErrFolderSystem
	}
	return nil
}

func systemFolderHeld(ctx context.Context, db dependency.DB, id int) (bool, error) {
	marks, err := storeutil.QueryListNamed[systemFolderMarks](ctx, db, `
		SELECT COALESCE(system_role, '') AS role, COALESCE(tech_card_id, 0) AS card,
			COALESCE(fitting_id, 0) AS fitting, COALESCE(system_key, '') AS skey
		FROM library_folder WHERE id = :id`, map[string]any{"id": id})
	if err != nil {
		return false, fmt.Errorf("failed to read library folder marks: %w", err)
	}
	if len(marks) == 0 || !entity.IsTechCardFolderRole(marks[0].Role) {
		return false, nil
	}
	m := marks[0]
	switch m.Role {
	case entity.LibraryFolderRoleCollection:
		return collectionHeld(ctx, db, m.Key)
	case entity.LibraryFolderRoleFitting:
		if m.Card <= 0 || m.Fitting <= 0 {
			return false, nil
		}
		n, err := storeutil.QueryCountNamed(ctx, db, `
			SELECT COUNT(*) FROM fitting f JOIN tech_card tc ON tc.id = f.tech_card_id
			WHERE f.id = :fitting AND f.tech_card_id = :card`,
			map[string]any{"fitting": m.Fitting, "card": m.Card})
		if err != nil {
			return false, fmt.Errorf("failed to check fitting of system folder: %w", err)
		}
		return n > 0, nil
	default:
		if m.Card <= 0 {
			return false, nil
		}
		n, err := storeutil.QueryCountNamed(ctx, db,
			`SELECT COUNT(*) FROM tech_card WHERE id = :card`, map[string]any{"card": m.Card})
		if err != nil {
			return false, fmt.Errorf("failed to check tech card of system folder: %w", err)
		}
		return n > 0, nil
	}
}

// collectionHeld reports whether an ordinary card's collection maps to key. The key is computed in
// Go (entity.TechCardCollectionKey) exactly as the filer computes it, so the two never disagree.
func collectionHeld(ctx context.Context, db dependency.DB, key string) (bool, error) {
	rows, err := storeutil.QueryListNamed[struct {
		Collection string `db:"collection"`
	}](ctx, db, `
		SELECT DISTINCT COALESCE(collection, '') AS collection FROM tech_card
		WHERE create_request_id IS NULL OR create_request_id NOT LIKE :`+systemKeyPatternParam,
		map[string]any{systemKeyPatternParam: systemKeyPattern})
	if err != nil {
		return false, fmt.Errorf("failed to check collection of system folder: %w", err)
	}
	for _, r := range rows {
		if entity.TechCardCollectionKey(r.Collection) == key {
			return true, nil
		}
	}
	return false, nil
}
