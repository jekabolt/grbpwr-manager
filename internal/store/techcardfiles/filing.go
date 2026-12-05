package techcardfiles

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// systemKeyPattern is bound, never spelled in SQL: the prefix holds a ':' that sqlx's named-param
// scanner would read as a bind name (see store/techcard techCardNotSystemSQL).
const (
	systemKeyPatternParam = "systemKeyPattern"
	systemKeyPattern      = entity.TechCardSystemKeyPrefix + "%"
)

// Item sources of library_card_filed.
const (
	itemSourceMedia = "media"
	itemSourceFile  = "file"
)

// Priorities of the media and file sources: a row reached by several sources files under the
// lowest number (a moodboard picture also used in a sample stays a moodboard picture).
const (
	prioMoodboard   = 1
	prioFitting     = 2
	prioPrototyping = 3
	prioOther       = 5
	prioDxf         = 1
)

type cardRow struct {
	Id          int            `db:"id"`
	Collection  string         `db:"collection"`
	StyleNumber string         `db:"style_number"`
	Name        string         `db:"name"`
	RequestKey  sql.NullString `db:"create_request_id"`
}

func (c cardRow) key() string { return entity.TechCardCollectionKey(c.Collection) }

type fittingRow struct {
	Id   int       `db:"id"`
	Date time.Time `db:"fitting_date"`
}

// cardResult is one filed card: its collection's folder name (the report line) and its numbers.
type cardResult struct {
	ok         bool
	collection string
	counts     entity.TechCardFilingCounts
}

func listCardIDs(ctx context.Context, db dependency.DB) ([]int, error) {
	type idRow struct {
		Id int `db:"id"`
	}
	rows, err := storeutil.QueryListNamed[idRow](ctx, db,
		`SELECT id FROM tech_card
		 WHERE (create_request_id IS NULL OR create_request_id NOT LIKE :`+systemKeyPatternParam+`)
		 ORDER BY id`, map[string]any{systemKeyPatternParam: systemKeyPattern})
	if err != nil {
		return nil, fmt.Errorf("failed to list tech cards to file: %w", err)
	}
	out := make([]int, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Id)
	}
	return out, nil
}

// fileCard files one card inside the caller's transaction. ok=false: no such card, or a
// backend-owned system card — nothing done.
func fileCard(ctx context.Context, db dependency.DB, cardID int) (cardResult, error) {
	// The folder lock first: every filing and every folder structure write queues on it, so the
	// card, link and media reads below never interleave with another filing.
	t, err := lockFolders(ctx, db)
	if err != nil {
		return cardResult{}, err
	}
	cards, err := storeutil.QueryListNamed[cardRow](ctx, db, `
		SELECT id, COALESCE(collection, '') AS collection, COALESCE(style_number, '') AS style_number,
			COALESCE(name, '') AS name, create_request_id
		FROM tech_card WHERE id = :id`, map[string]any{"id": cardID})
	if err != nil {
		return cardResult{}, fmt.Errorf("failed to read tech card: %w", err)
	}
	if len(cards) == 0 || (cards[0].RequestKey.Valid && entity.IsTechCardSystemKey(cards[0].RequestKey.String)) {
		return cardResult{}, nil
	}
	card := cards[0]
	res := cardResult{ok: true, collection: entity.TechCardCollectionFolderName(card.key())}
	res.counts.Cards = 1

	fittings, err := storeutil.QueryListNamed[fittingRow](ctx, db,
		`SELECT id, fitting_date FROM fitting WHERE tech_card_id = :id ORDER BY id`, map[string]any{"id": cardID})
	if err != nil {
		return res, fmt.Errorf("failed to read fittings: %w", err)
	}
	f := &filer{db: db, tree: t, card: card, counts: &res.counts}
	folders, err := f.ensureFolders(ctx, fittings)
	if err != nil {
		return res, err
	}
	if res.counts.PatternsMirrored, err = mirrorPatterns(ctx, db, cardID); err != nil {
		return res, err
	}
	if res.counts.MediaFiled, err = fileMedia(ctx, db, cardID, folders); err != nil {
		return res, err
	}
	if res.counts.FilesFiled, err = fileLibraryFiles(ctx, db, cardID, folders); err != nil {
		return res, err
	}
	return res, nil
}

// cardTasksSQL is "a task of the card": on the card itself, on one of its fittings or samples.
const cardTasksSQL = `(t.tech_card_id = :card
	OR t.fitting_id IN (SELECT fx.id FROM fitting fx WHERE fx.tech_card_id = :card)
	OR t.sample_id IN (SELECT sx.id FROM sample sx WHERE sx.tech_card_id = :card))`

// cardMediaSQL is every media row tied to the card (store/content mediaRefRegistry, the tech card,
// fitting, sample, design and task branches, plus design_reference) with its priority, filtered to
// rows out of every folder and never filed before. Integer columns only, so the UNION has no
// collation to reconcile.
const cardMediaSQL = `
SELECT u.media_id, u.prio, u.fitting_id FROM (
	SELECT tcm.media_id, 1 AS prio, 0 AS fitting_id FROM tech_card_media tcm
		WHERE tcm.tech_card_id = :card AND tcm.category = 'moodboard'
	UNION ALL SELECT fm.media_id, 2, fm.fitting_id FROM fitting_media fm
		JOIN fitting f ON f.id = fm.fitting_id WHERE f.tech_card_id = :card
	UNION ALL SELECT fc.media_id, 2, fc.fitting_id FROM fitting_callout fc
		JOIN fitting f ON f.id = fc.fitting_id WHERE f.tech_card_id = :card AND fc.media_id IS NOT NULL
	UNION ALL SELECT tcm.media_id, 3, 0 FROM tech_card_media tcm
		WHERE tcm.tech_card_id = :card AND tcm.category <> 'moodboard'
	UNION ALL SELECT dm.media_id, 3, 0 FROM tech_card_detail_media dm
		JOIN tech_card_detail d ON d.id = dm.detail_id WHERE d.tech_card_id = :card
	UNION ALL SELECT om.media_id, 3, 0 FROM tech_card_operation_media om
		JOIN tech_card_operation o ON o.id = om.tech_card_operation_id WHERE o.tech_card_id = :card
	UNION ALL SELECT dp.media_id, 3, 0 FROM design_picture dp WHERE dp.tech_card_id = :card
	UNION ALL SELECT da.media_id, 3, 0 FROM design_asset da WHERE da.tech_card_id = :card AND da.media_id IS NOT NULL
	UNION ALL SELECT del.base_media_id, 3, 0 FROM design_edit_layer del
		WHERE del.tech_card_id = :card AND del.base_media_id IS NOT NULL
	UNION ALL SELECT del.source_media_id, 3, 0 FROM design_edit_layer del
		WHERE del.tech_card_id = :card AND del.source_media_id IS NOT NULL
	UNION ALL SELECT del.raster_media_id, 3, 0 FROM design_edit_layer del
		WHERE del.tech_card_id = :card AND del.raster_media_id IS NOT NULL
	UNION ALL SELECT sm.media_id, 3, 0 FROM sample_media sm
		JOIN sample s ON s.id = sm.sample_id WHERE s.tech_card_id = :card
	UNION ALL SELECT dr.media_id, 3, 0 FROM design_reference dr WHERE dr.tech_card_id = :card
	UNION ALL SELECT tcc.media_id, 5, 0 FROM tech_card_callout tcc
		WHERE tcc.tech_card_id = :card AND tcc.media_id IS NOT NULL
	UNION ALL SELECT cl.logo_media_id, 5, 0 FROM tech_card_care_label cl
		WHERE cl.tech_card_id = :card AND cl.logo_media_id IS NOT NULL
	UNION ALL SELECT glm.media_id, 5, 0 FROM tech_card_garment_label_media glm
		JOIN tech_card_garment_label gl ON gl.id = glm.label_id WHERE gl.tech_card_id = :card
	UNION ALL SELECT pk.packed_media_id, 5, 0 FROM tech_card_packaging pk
		WHERE pk.tech_card_id = :card AND pk.packed_media_id IS NOT NULL
	UNION ALL SELECT pkm.media_id, 5, 0 FROM tech_card_packaging_media pkm WHERE pkm.tech_card_id = :card
	UNION ALL SELECT pim.media_id, 5, 0 FROM tech_card_packaging_item_media pim
		JOIN tech_card_packaging_item pi ON pi.id = pim.item_id WHERE pi.tech_card_id = :card
	UNION ALL SELECT scp.media_id, 5, 0 FROM tech_card_size_chart_picture scp
		WHERE scp.tech_card_id = :card AND scp.media_id IS NOT NULL
	UNION ALL SELECT tm.media_id, 5, 0 FROM task_media tm JOIN task t ON t.id = tm.task_id WHERE ` + cardTasksSQL + `
) u
JOIN media m ON m.id = u.media_id
WHERE m.lib_folder_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM library_card_filed lcf
	WHERE lcf.item_source = 'media' AND lcf.item_id = u.media_id)`

// cardFilesSQL is every library_file row tied to the card: its pattern mirror rows (dxf), task
// attachments, garment label artwork and piece prints (other); filtered like cardMediaSQL.
const cardFilesSQL = `
SELECT u.file_id, u.prio FROM (
	SELECT lf.id AS file_id, 1 AS prio FROM library_pattern_mirror pm
		JOIN library_file lf ON lf.object_key = pm.object_key
		WHERE pm.tech_card_id = :card AND lf.source = '` + entity.LibraryFileSourceTechCardPattern + `'
	UNION ALL SELECT tf.file_id, 5 FROM task_file tf JOIN task t ON t.id = tf.task_id WHERE ` + cardTasksSQL + `
	UNION ALL SELECT glf.library_file_id, 5 FROM tech_card_garment_label_file glf
		JOIN tech_card_garment_label gl ON gl.id = glf.label_id WHERE gl.tech_card_id = :card
	UNION ALL SELECT glp.library_file_id, 5 FROM tech_card_garment_label_print glp
		JOIN tech_card_garment_label gl ON gl.id = glp.label_id
		WHERE gl.tech_card_id = :card AND glp.library_file_id IS NOT NULL
) u
JOIN library_file lf2 ON lf2.id = u.file_id
WHERE lf2.folder_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM library_card_filed lcf
	WHERE lcf.item_source = 'file' AND lcf.item_id = u.file_id)`

type mediaTarget struct {
	MediaId   int `db:"media_id"`
	Prio      int `db:"prio"`
	FittingId int `db:"fitting_id"`
}

type fileTarget struct {
	FileId int `db:"file_id"`
	Prio   int `db:"prio"`
}

// fileMedia puts the card's unfiled media into their folders and records them.
func fileMedia(ctx context.Context, db dependency.DB, cardID int, folders cardFolders) (int, error) {
	rows, err := storeutil.QueryListNamed[mediaTarget](ctx, db, cardMediaSQL, map[string]any{"card": cardID})
	if err != nil {
		return 0, fmt.Errorf("failed to collect tech card media: %w", err)
	}
	best := map[int]mediaTarget{}
	for _, r := range rows {
		cur, ok := best[r.MediaId]
		if !ok || r.Prio < cur.Prio || (r.Prio == cur.Prio && r.FittingId > 0 && (cur.FittingId == 0 || r.FittingId < cur.FittingId)) {
			best[r.MediaId] = r
		}
	}
	byFolder := map[int][]int{}
	for id, r := range best {
		var folder *folderRow
		switch r.Prio {
		case prioMoodboard:
			folder = folders.byRole[entity.LibraryFolderRoleMoodboard]
		case prioFitting:
			if folder = folders.byFitting[r.FittingId]; folder == nil {
				folder = folders.byRole[entity.LibraryFolderRoleFittings]
			}
		case prioPrototyping:
			folder = folders.byRole[entity.LibraryFolderRolePrototyping]
		default:
			folder = folders.byRole[entity.LibraryFolderRoleOther]
		}
		if folder != nil {
			byFolder[folder.Id] = append(byFolder[folder.Id], id)
		}
	}
	return assign(ctx, db, cardID, byFolder, itemSourceMedia,
		`UPDATE media SET lib_folder_id = :folder WHERE id IN (:ids) AND lib_folder_id IS NULL`)
}

// fileLibraryFiles puts the card's unfiled library files into their folders and records them.
func fileLibraryFiles(ctx context.Context, db dependency.DB, cardID int, folders cardFolders) (int, error) {
	rows, err := storeutil.QueryListNamed[fileTarget](ctx, db, cardFilesSQL, map[string]any{"card": cardID})
	if err != nil {
		return 0, fmt.Errorf("failed to collect tech card library files: %w", err)
	}
	best := map[int]int{}
	for _, r := range rows {
		if cur, ok := best[r.FileId]; !ok || r.Prio < cur {
			best[r.FileId] = r.Prio
		}
	}
	byFolder := map[int][]int{}
	for id, prio := range best {
		folder := folders.byRole[entity.LibraryFolderRoleOther]
		if prio == prioDxf {
			folder = folders.byRole[entity.LibraryFolderRoleDxf]
		}
		if folder != nil {
			byFolder[folder.Id] = append(byFolder[folder.Id], id)
		}
	}
	return assign(ctx, db, cardID, byFolder, itemSourceFile,
		`UPDATE library_file SET folder_id = :folder, updated_at = updated_at WHERE id IN (:ids) AND folder_id IS NULL`)
}

// assign runs update per target folder and records every filed row in library_card_filed, so it
// is never moved again whatever a person does with it.
func assign(ctx context.Context, db dependency.DB, cardID int, byFolder map[int][]int, source, update string) (int, error) {
	folderIDs := make([]int, 0, len(byFolder))
	for id := range byFolder {
		folderIDs = append(folderIDs, id)
	}
	sort.Ints(folderIDs)
	filed := 0
	for _, folderID := range folderIDs {
		ids := byFolder[folderID]
		sort.Ints(ids)
		n, err := storeutil.ExecNamedRows(ctx, db, update, map[string]any{"folder": folderID, "ids": ids})
		if err != nil {
			return filed, fmt.Errorf("failed to file %s rows: %w", source, err)
		}
		filed += int(n)
		if err := storeutil.ExecNamed(ctx, db, `
			INSERT INTO library_card_filed (item_source, item_id, tech_card_id)
			SELECT :source, x.id, :card FROM `+filedTable(source)+` x
			WHERE x.id IN (:ids)
			  AND NOT EXISTS (SELECT 1 FROM library_card_filed lcf WHERE lcf.item_source = :source AND lcf.item_id = x.id)`,
			map[string]any{"source": source, "card": cardID, "ids": ids}); err != nil {
			return filed, fmt.Errorf("failed to record filed %s rows: %w", source, err)
		}
	}
	return filed, nil
}

func filedTable(source string) string {
	if source == itemSourceMedia {
		return "media"
	}
	return "library_file"
}

type patternRow struct {
	URL      string       `db:"url"`
	Filename string       `db:"filename"`
	Size     int64        `db:"size_bytes"`
	Sha256   string       `db:"sha256"`
	At       sql.NullTime `db:"at"`
}

// maxObjectKeyLen is the width of library_file.object_key and library_pattern_mirror.object_key.
const maxObjectKeyLen = 512

// mirrorPatterns creates a library_file mirror row for every pattern object of the card (current
// versions and history) that was never mirrored before, and remembers the key. A key another card
// mirrored first, or one whose mirror row a person deleted, is left alone.
func mirrorPatterns(ctx context.Context, db dependency.DB, cardID int) (int, error) {
	var all []patternRow
	for _, q := range []string{
		`SELECT url, COALESCE(filename, '') AS filename, COALESCE(size_bytes, 0) AS size_bytes,
			COALESCE(sha256, '') AS sha256, COALESCE(uploaded_at, created_at) AS at
		 FROM tech_card_size_pattern WHERE tech_card_id = :card ORDER BY id`,
		`SELECT url, COALESCE(filename, '') AS filename, COALESCE(size_bytes, 0) AS size_bytes,
			COALESCE(sha256, '') AS sha256, COALESCE(uploaded_at, replaced_at) AS at
		 FROM tech_card_size_pattern_history WHERE tech_card_id = :card ORDER BY id`,
	} {
		rows, err := storeutil.QueryListNamed[patternRow](ctx, db, q, map[string]any{"card": cardID})
		if err != nil {
			return 0, fmt.Errorf("failed to read tech card patterns: %w", err)
		}
		all = append(all, rows...)
	}
	type pending struct {
		key string
		row patternRow
	}
	var todo []pending
	seen := map[string]bool{}
	for _, p := range all {
		key, ok := storeutil.PatternObjectKey(p.URL)
		if !ok || key == "" || len(key) > maxObjectKeyLen || len(p.URL) > 1024 || seen[key] {
			continue
		}
		seen[key] = true
		todo = append(todo, pending{key: key, row: p})
	}
	if len(todo) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(todo))
	for _, p := range todo {
		keys = append(keys, p.key)
	}
	type keyRow struct {
		Key string `db:"object_key"`
	}
	known := map[string]bool{}
	rows, err := storeutil.QueryListNamed[keyRow](ctx, db,
		`SELECT object_key FROM library_pattern_mirror WHERE object_key IN (:keys)`, map[string]any{"keys": keys})
	if err != nil {
		return 0, fmt.Errorf("failed to read pattern mirrors: %w", err)
	}
	for _, r := range rows {
		known[r.Key] = true
	}
	existing := map[string]bool{}
	rows, err = storeutil.QueryListNamed[keyRow](ctx, db,
		`SELECT object_key FROM library_file WHERE object_key IN (:keys)`, map[string]any{"keys": keys})
	if err != nil {
		return 0, fmt.Errorf("failed to read library files by key: %w", err)
	}
	for _, r := range rows {
		existing[r.Key] = true
	}

	created := 0
	for _, p := range todo {
		if known[p.key] {
			continue
		}
		if !existing[p.key] {
			at := time.Now().UTC()
			if p.row.At.Valid {
				at = p.row.At.Time
			}
			if err := storeutil.ExecNamed(ctx, db, `
				INSERT INTO library_file (object_key, file_name, content_type, size_bytes, sha256, uploaded_by,
					source, source_url, created_at, updated_at)
				VALUES (:key, :name, :contentType, :size, :sha, '', :source, :url, :at, :at)`,
				map[string]any{
					"key": p.key, "name": mirrorFileName(p.row.Filename, p.key),
					"contentType": patternContentType(p.row.Filename, p.key), "size": max(p.row.Size, 0),
					"sha": mirrorSha(p.row.Sha256), "source": entity.LibraryFileSourceTechCardPattern,
					"url": p.row.URL, "at": at,
				}); err != nil {
				return created, fmt.Errorf("failed to create pattern mirror file: %w", err)
			}
			created++
		}
		if err := storeutil.ExecNamed(ctx, db,
			`INSERT INTO library_pattern_mirror (object_key, tech_card_id) VALUES (:key, :card)`,
			map[string]any{"key": p.key, "card": cardID}); err != nil {
			return created, fmt.Errorf("failed to remember pattern mirror: %w", err)
		}
	}
	return created, nil
}

// mirrorFileName is the pattern's own file name, else the object's base name, cut to the column.
func mirrorFileName(filename, key string) string {
	n := strings.TrimSpace(filename)
	if n == "" {
		n = path.Base(key)
	}
	if utf8.RuneCountInString(n) > 255 {
		n = string([]rune(n)[:255])
	}
	return n
}

// patternContentType is the library's word for a pattern file by its extension: a DXF drawing,
// a PDF, anything else plain bytes (download only).
func patternContentType(filename, key string) string {
	name := filename
	if strings.TrimSpace(name) == "" {
		name = key
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".dxf":
		return "image/vnd.dxf"
	case ".pdf":
		return "application/pdf"
	}
	return "application/octet-stream"
}

// mirrorSha keeps a well-formed hex sha256 and drops anything else (the column is CHAR(64)).
func mirrorSha(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 64 {
		return ""
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	return s
}
