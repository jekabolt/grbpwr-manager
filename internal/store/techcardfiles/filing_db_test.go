package techcardfiles_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard"
	"github.com/jekabolt/grbpwr-manager/internal/testdbguard/pkgdb"
	"github.com/stretchr/testify/require"
)

// Filing DB tests run only against the disposable container of ~/.claude/scripts/test-db.sh (CI=1,
// MYSQL_*). Every name carries a per-test random tag: the folder table is shared by every test of
// the run. FileAll is only ever called as a dry run here — a real run would file the cards of
// other packages' tests running against the same database.

var (
	dbOnce sync.Once
	dbRep  dependency.Repository
	dbRaw  *sql.DB
	dbErr  error
)

func filingDB(t *testing.T) (dependency.Repository, *sql.DB) {
	t.Helper()
	if os.Getenv("CI") != "1" {
		t.Skip("tech card filing DB tests run only against a disposable container (CI=1)")
	}
	host, port := os.Getenv("MYSQL_HOST"), os.Getenv("MYSQL_PORT")
	user, name := os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_DATABASE")
	if host == "" || port == "" || user == "" || name == "" {
		t.Skip("MYSQL_* of the disposable container are not set")
	}
	// A database of its own (grbpwr_techcardfiles_test): store packages run in parallel, no -p 1.
	dsn, err := pkgdb.DSN("techcardfiles")
	if err != nil {
		t.Fatalf("techcardfiles DB tests: %v", err)
	}
	if err := testdbguard.CheckMySQLDSN(dsn); err != nil {
		t.Fatalf("filing DB tests refuse to open MySQL: %v", err)
	}
	dbOnce.Do(func() {
		ctx := context.Background()
		if dbRaw, dbErr = sql.Open("mysql", dsn); dbErr != nil {
			return
		}
		if dbErr = dbRaw.Ping(); dbErr != nil {
			return
		}
		dbRep, dbErr = store.NewForTest(ctx, store.Config{DSN: dsn, Automigrate: true, MaxOpenConnections: 10, MaxIdleConnections: 5})
	})
	require.NoError(t, dbErr)
	require.NotNil(t, dbRep)
	return dbRep, dbRaw
}

func superCtx() context.Context {
	return authsrv.PutAdminAuthz(context.Background(), authsrv.AdminAuthz{Super: true})
}

// fx is one test's fixture: what it inserted, removed again at cleanup in FK order.
type fx struct {
	t        *testing.T
	rep      dependency.Repository
	raw      *sql.DB
	tag      string
	cards    []int
	fittings []int
	tasks    []int
	media    []int
	files    []int
	keys     []string
}

func newFx(t *testing.T) *fx {
	rep, raw := filingDB(t)
	f := &fx{t: t, rep: rep, raw: raw, tag: strings.ReplaceAll(uuid.NewString(), "-", "")[:10]}
	t.Cleanup(f.cleanup)
	return f
}

func (f *fx) cleanup() {
	r := f.raw
	for _, id := range f.tasks {
		_, _ = r.Exec(`DELETE FROM task WHERE id = ?`, id)
	}
	for _, id := range f.fittings {
		_, _ = r.Exec(`DELETE FROM fitting WHERE id = ?`, id)
	}
	for _, id := range f.cards {
		_, _ = r.Exec(`DELETE FROM library_card_filed WHERE tech_card_id = ?`, id)
		_, _ = r.Exec(`DELETE FROM library_pattern_mirror WHERE tech_card_id = ?`, id)
		_, _ = r.Exec(`DELETE FROM tech_card WHERE id = ?`, id)
	}
	for _, k := range f.keys {
		_, _ = r.Exec(`DELETE FROM library_card_filed WHERE item_source = 'file'
			AND item_id IN (SELECT id FROM library_file WHERE object_key = ?)`, k)
		_, _ = r.Exec(`DELETE FROM library_file WHERE object_key = ?`, k)
		_, _ = r.Exec(`DELETE FROM library_pattern_mirror WHERE object_key = ?`, k)
	}
	for _, id := range f.files {
		_, _ = r.Exec(`DELETE FROM library_card_filed WHERE item_source = 'file' AND item_id = ?`, id)
		_, _ = r.Exec(`DELETE FROM library_file WHERE id = ?`, id)
	}
	folders := f.tagFolders()
	for _, id := range folders {
		_, _ = r.Exec(`UPDATE media SET lib_folder_id = NULL WHERE lib_folder_id = ?`, id)
		_, _ = r.Exec(`UPDATE library_file SET folder_id = NULL WHERE folder_id = ?`, id)
	}
	for pass := 0; pass < entity.LibraryFolderMaxDepth+2; pass++ {
		for _, id := range folders {
			_, _ = r.Exec(`DELETE FROM library_folder WHERE id = ?`, id)
		}
	}
	for _, id := range f.media {
		_, _ = r.Exec(`DELETE FROM library_card_filed WHERE item_source = 'media' AND item_id = ?`, id)
		_, _ = r.Exec(`DELETE FROM media WHERE id = ?`, id)
	}
}

// tagFolders is every folder whose name carries the tag, with everything under it.
func (f *fx) tagFolders() []int {
	rows, err := f.raw.Query(`SELECT id, COALESCE(parent_id, 0), name FROM library_folder`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	children := map[int][]int{}
	var queue []int
	for rows.Next() {
		var id, parent int
		var name string
		if rows.Scan(&id, &parent, &name) != nil {
			return nil
		}
		children[parent] = append(children[parent], id)
		if strings.Contains(strings.ToLower(name), f.tag) {
			queue = append(queue, id)
		}
	}
	seen := map[int]bool{}
	var out []int
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		queue = append(queue, children[id]...)
	}
	return out
}

func (f *fx) exec(q string, args ...any) int {
	f.t.Helper()
	res, err := f.raw.Exec(q, args...)
	require.NoError(f.t, err, q)
	id, err := res.LastInsertId()
	require.NoError(f.t, err)
	return int(id)
}

// card inserts a tech card; an empty style number is stored as NULL (the column is unique).
func (f *fx) card(collection, style, name string) int {
	var styleNumber any
	if style != "" {
		styleNumber = style
	}
	id := f.exec(`INSERT INTO tech_card (style_number, name, collection) VALUES (?, ?, ?)`, styleNumber, name, collection)
	f.cards = append(f.cards, id)
	return id
}

func (f *fx) newMedia() int {
	key := uuid.NewString()
	id := f.exec(`INSERT INTO media
		(full_size, full_size_width, full_size_height, thumbnail, thumbnail_width, thumbnail_height,
		 compressed, compressed_width, compressed_height)
		VALUES (?, 100, 100, ?, 10, 10, ?, 50, 50)`,
		"probe/"+key+"-full.png", "probe/"+key+"-thumb.png", "probe/"+key+"-small.png")
	f.media = append(f.media, id)
	return id
}

func (f *fx) cardMedia(card, media int, category string) {
	f.exec(`INSERT INTO tech_card_media (tech_card_id, media_id, category, display_order) VALUES (?, ?, ?, 0)`,
		card, media, category)
}

func (f *fx) fitting(card int, date string) int {
	id := f.exec(`INSERT INTO fitting (tech_card_id, fitting_date) VALUES (?, ?)`, card, date)
	f.fittings = append(f.fittings, id)
	return id
}

func (f *fx) fittingMedia(fitting, media int) {
	f.exec(`INSERT INTO fitting_media (fitting_id, media_id) VALUES (?, ?)`, fitting, media)
}

func (f *fx) sample(card, number int) int {
	return f.exec(`INSERT INTO sample (tech_card_id, number) VALUES (?, ?)`, card, number)
}

func (f *fx) sampleMedia(sample, media int) {
	f.exec(`INSERT INTO sample_media (sample_id, media_id) VALUES (?, ?)`, sample, media)
}

func (f *fx) designPicture(card, media int) int {
	return f.exec(`INSERT INTO design_picture (tech_card_id, media_id, ordinal, kind, source_class)
		VALUES (?, ?, 0, 'flat', 'ai')`, card, media)
}

func (f *fx) designReference(card, media int) {
	f.exec(`INSERT INTO design_reference (tech_card_id, media_id, role, ordinal, set_by, set_at)
		VALUES (?, ?, 'front', 0, 'probe', UTC_TIMESTAMP(6))`, card, media)
}

func (f *fx) careLabelLogo(card, media int) {
	f.exec(`INSERT INTO tech_card_care_label (tech_card_id, logo_media_id) VALUES (?, ?)`, card, media)
}

// task makes a task on the card, or on the fitting when card is 0.
func (f *fx) task(card, fitting int) int {
	var c, ft any
	if card > 0 {
		c = card
	}
	if fitting > 0 {
		ft = fitting
	}
	id := f.exec(`INSERT INTO task (title, board, status, tech_card_id, fitting_id) VALUES (?, 'design', 'todo', ?, ?)`,
		"filing "+f.tag, c, ft)
	f.tasks = append(f.tasks, id)
	return id
}

func (f *fx) taskMedia(task, media int) {
	f.exec(`INSERT INTO task_media (task_id, media_id) VALUES (?, ?)`, task, media)
}

func (f *fx) libraryFile() int {
	id := f.exec(`INSERT INTO library_file (object_key, file_name, content_type, size_bytes, sha256, uploaded_by)
		VALUES (CONCAT('files-library/test-', UUID_SHORT()), 'spec.pdf', 'application/pdf', 10, '', 'probe')`)
	f.files = append(f.files, id)
	return id
}

func (f *fx) taskFile(task, file int) {
	f.exec(`INSERT INTO task_file (task_id, file_id) VALUES (?, ?)`, task, file)
}

func (f *fx) patternURL(filename string) (string, string) {
	key := "base/tech-card-patterns/2026/test-" + f.tag + "-" + uuid.NewString()[:8] + "/" + filename
	f.keys = append(f.keys, key)
	return "https://patterns.fra1.digitaloceanspaces.com/" + key, key
}

// pattern puts a current pattern version on the card and answers its object key.
func (f *fx) pattern(card int, filename string) (string, string) {
	f.t.Helper()
	var sizeID int
	require.NoError(f.t, f.raw.QueryRow(`SELECT id FROM size ORDER BY id LIMIT 1`).Scan(&sizeID))
	url, key := f.patternURL(filename)
	f.exec(`INSERT INTO tech_card_size_pattern (tech_card_id, size_id, url, filename, display_order) VALUES (?, ?, ?, ?, 0)`,
		card, sizeID, url, filename)
	return url, key
}

// patternHistory puts a replaced pattern version on the card and answers its object key.
func (f *fx) patternHistory(card int, filename string) string {
	url, key := f.patternURL(filename)
	f.exec(`INSERT INTO tech_card_size_pattern_history (tech_card_id, url, filename) VALUES (?, ?, ?)`, card, url, filename)
	return key
}

type folder struct {
	Id      int
	Parent  int
	Name    string
	Role    string
	Card    int
	Fitting int
	Key     string
}

func (f *fx) folderByID(id int) folder {
	f.t.Helper()
	var r folder
	require.NoError(f.t, f.raw.QueryRow(`SELECT id, COALESCE(parent_id, 0), name, COALESCE(system_role, ''),
		COALESCE(tech_card_id, 0), COALESCE(fitting_id, 0), COALESCE(system_key, '')
		FROM library_folder WHERE id = ?`, id).Scan(&r.Id, &r.Parent, &r.Name, &r.Role, &r.Card, &r.Fitting, &r.Key))
	return r
}

// role finds a card's system folder by role (the fitting folder by fitting).
func (f *fx) role(card int, role string, fitting int) folder {
	f.t.Helper()
	var id int
	require.NoError(f.t, f.raw.QueryRow(`SELECT id FROM library_folder
		WHERE tech_card_id = ? AND system_role = ? AND COALESCE(fitting_id, 0) = ?`, card, role, fitting).Scan(&id),
		"%s folder of card", role)
	return f.folderByID(id)
}

func (f *fx) countFolders(card int) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.raw.QueryRow(`SELECT COUNT(*) FROM library_folder WHERE tech_card_id = ?`, card).Scan(&n))
	return n
}

func (f *fx) mediaFolder(id int) int {
	f.t.Helper()
	var v sql.NullInt64
	require.NoError(f.t, f.raw.QueryRow(`SELECT lib_folder_id FROM media WHERE id = ?`, id).Scan(&v))
	return int(v.Int64)
}

func (f *fx) fileFolder(id int) int {
	f.t.Helper()
	var v sql.NullInt64
	require.NoError(f.t, f.raw.QueryRow(`SELECT folder_id FROM library_file WHERE id = ?`, id).Scan(&v))
	return int(v.Int64)
}

type mirrorRow struct {
	Id          int
	Folder      int
	Name        string
	ContentType string
	Source      string
	SourceURL   string
}

func (f *fx) mirror(key string) (mirrorRow, bool) {
	f.t.Helper()
	var r mirrorRow
	var folderID sql.NullInt64
	err := f.raw.QueryRow(`SELECT id, folder_id, file_name, content_type, COALESCE(source, ''), COALESCE(source_url, '')
		FROM library_file WHERE object_key = ?`, key).Scan(&r.Id, &folderID, &r.Name, &r.ContentType, &r.Source, &r.SourceURL)
	if err == sql.ErrNoRows {
		return r, false
	}
	require.NoError(f.t, err)
	r.Folder = int(folderID.Int64)
	return r, true
}

func (f *fx) file(id int) error { return f.rep.TechCardFiles().File(context.Background(), id) }

func (f *fx) dryRunLine(collection string) (entity.TechCardFilingCollection, bool) {
	f.t.Helper()
	report, err := f.rep.TechCardFiles().FileAll(context.Background(), true)
	require.NoError(f.t, err)
	require.True(f.t, report.DryRun)
	for _, line := range report.Collections {
		if line.Collection == collection {
			return line, true
		}
	}
	return entity.TechCardFilingCollection{}, false
}

func (f *fx) style(n int) string { return fmt.Sprintf("%s-%02d", strings.ToUpper(f.tag), n) }

func TestFilingFilesEverySourceAndDryRunWritesNothing(t *testing.T) {
	f := newFx(t)
	card := f.card("  SS26   "+strings.ToUpper(f.tag)+" ", f.style(1), "Wool Coat")
	collection := "ss26 " + f.tag

	mood := f.newMedia()
	f.cardMedia(card, mood, "moodboard")
	technical := f.newMedia()
	f.cardMedia(card, technical, "technical")
	fit := f.fitting(card, "2026-10-21")
	fitPic := f.newMedia()
	f.fittingMedia(fit, fitPic)
	smp := f.sample(card, 1)
	smpPic := f.newMedia()
	f.sampleMedia(smp, smpPic)
	f.sampleMedia(smp, mood) // also a moodboard picture: the moodboard wins
	band := f.newMedia()
	f.designPicture(card, band)
	ref := f.newMedia()
	f.designReference(card, ref)
	logo := f.newMedia()
	f.careLabelLogo(card, logo)
	task := f.task(card, 0)
	taskPic := f.newMedia()
	f.taskMedia(task, taskPic)
	doc := f.libraryFile()
	f.taskFile(task, doc)
	_, dxfKey := f.pattern(card, "front.dxf")
	pdfKey := f.patternHistory(card, "front v1.pdf")

	// A dry run answers exactly what the real run will do, and writes nothing.
	line, ok := f.dryRunLine(collection)
	require.True(t, ok, "dry run report has the card's collection line")
	require.Equal(t, entity.TechCardFilingCounts{
		Cards: 1, FoldersCreated: 8, MediaFiled: 8, FilesFiled: 3, PatternsMirrored: 2,
	}, line.TechCardFilingCounts)
	require.Zero(t, f.countFolders(card), "dry run created no folder")
	require.Empty(t, f.tagFolders(), "dry run created no collection folder")
	for _, m := range []int{mood, technical, fitPic, smpPic, band, ref, logo, taskPic} {
		require.Zero(t, f.mediaFolder(m), "dry run filed no media")
	}
	require.Zero(t, f.fileFolder(doc))
	for _, k := range []string{dxfKey, pdfKey} {
		_, exists := f.mirror(k)
		require.False(t, exists, "dry run created no mirror row")
	}
	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT COUNT(*) FROM library_card_filed WHERE tech_card_id = ?`, card).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, f.raw.QueryRow(`SELECT COUNT(*) FROM library_pattern_mirror WHERE tech_card_id = ?`, card).Scan(&n))
	require.Zero(t, n)

	require.NoError(t, f.file(card))

	item := f.role(card, entity.LibraryFolderRoleItem, 0)
	require.Equal(t, strings.ToLower(f.style(1))+" wool coat", item.Name)
	coll := f.folderByID(item.Parent)
	require.Equal(t, entity.LibraryFolderRoleCollection, coll.Role)
	require.Equal(t, collection, coll.Name)
	require.Equal(t, collection, coll.Key)
	require.Zero(t, coll.Parent, "collection folders live at the root")
	sub := map[string]folder{}
	for _, role := range entity.TechCardFileSubfolderRoles() {
		r := f.role(card, role, 0)
		require.Equal(t, item.Id, r.Parent, role)
		require.Equal(t, role, r.Name)
		sub[role] = r
	}
	fitFolder := f.role(card, entity.LibraryFolderRoleFitting, fit)
	require.Equal(t, sub[entity.LibraryFolderRoleFittings].Id, fitFolder.Parent)
	require.Equal(t, "2026-10-21", fitFolder.Name)

	want := map[int]int{
		mood:      sub[entity.LibraryFolderRoleMoodboard].Id,
		technical: sub[entity.LibraryFolderRolePrototyping].Id,
		fitPic:    fitFolder.Id,
		smpPic:    sub[entity.LibraryFolderRolePrototyping].Id,
		band:      sub[entity.LibraryFolderRolePrototyping].Id,
		ref:       sub[entity.LibraryFolderRolePrototyping].Id,
		logo:      sub[entity.LibraryFolderRoleOther].Id,
		taskPic:   sub[entity.LibraryFolderRoleOther].Id,
	}
	for m, folderID := range want {
		require.Equal(t, folderID, f.mediaFolder(m), "media %d", m)
	}
	require.Equal(t, sub[entity.LibraryFolderRoleOther].Id, f.fileFolder(doc))

	dxf, ok := f.mirror(dxfKey)
	require.True(t, ok)
	require.Equal(t, sub[entity.LibraryFolderRoleDxf].Id, dxf.Folder)
	require.Equal(t, "front.dxf", dxf.Name)
	require.Equal(t, "image/vnd.dxf", dxf.ContentType)
	require.Equal(t, entity.LibraryFileSourceTechCardPattern, dxf.Source)
	require.Equal(t, "https://patterns.fra1.digitaloceanspaces.com/"+dxfKey, dxf.SourceURL)
	pdf, ok := f.mirror(pdfKey)
	require.True(t, ok)
	require.Equal(t, sub[entity.LibraryFolderRoleDxf].Id, pdf.Folder)
	require.Equal(t, "application/pdf", pdf.ContentType)

	// Idempotent: nothing left to do, and a second pass changes nothing.
	line, ok = f.dryRunLine(collection)
	require.True(t, ok)
	require.Equal(t, entity.TechCardFilingCounts{Cards: 1}, line.TechCardFilingCounts)
	before := f.countFolders(card)
	require.NoError(t, f.file(card))
	require.Equal(t, before, f.countFolders(card))
	require.Equal(t, item, f.role(card, entity.LibraryFolderRoleItem, 0))
}

func TestFilingSameDayFittingsRenameAndCollectionMove(t *testing.T) {
	f := newFx(t)
	card := f.card("FW26 "+f.tag, f.style(2), "Shirt")
	a := f.fitting(card, "2026-10-21")
	b := f.fitting(card, "2026-10-21")
	c := f.fitting(card, "2026-11-02")
	require.NoError(t, f.file(card))
	require.Equal(t, "2026-10-21", f.role(card, entity.LibraryFolderRoleFitting, a).Name)
	require.Equal(t, "2026-10-21 (2)", f.role(card, entity.LibraryFolderRoleFitting, b).Name)
	require.Equal(t, "2026-11-02", f.role(card, entity.LibraryFolderRoleFitting, c).Name)

	// Renamed card: the item folder is renamed in place.
	_, err := f.raw.Exec(`UPDATE tech_card SET name = 'Oxford Shirt' WHERE id = ?`, card)
	require.NoError(t, err)
	require.NoError(t, f.file(card))
	item := f.role(card, entity.LibraryFolderRoleItem, 0)
	require.Equal(t, strings.ToLower(f.style(2))+" oxford shirt", item.Name)
	oldColl := f.folderByID(item.Parent)
	require.Equal(t, "fw26 "+f.tag, oldColl.Name)

	// Changed collection: the item folder moves, its subtree with it; the emptied collection folder stays.
	_, err = f.raw.Exec(`UPDATE tech_card SET collection = ? WHERE id = ?`, "SS27 "+f.tag, card)
	require.NoError(t, err)
	require.NoError(t, f.file(card))
	moved := f.role(card, entity.LibraryFolderRoleItem, 0)
	require.Equal(t, item.Id, moved.Id, "the same folder, not a new one")
	newColl := f.folderByID(moved.Parent)
	require.Equal(t, entity.LibraryFolderRoleCollection, newColl.Role)
	require.Equal(t, "ss27 "+f.tag, newColl.Name)
	require.Equal(t, moved.Id, f.role(card, entity.LibraryFolderRoleFittings, 0).Parent)
	require.Equal(t, oldColl, f.folderByID(oldColl.Id), "the emptied collection folder stays as it was")

	// A deleted fitting's folder becomes an ordinary folder; its files stay.
	cFolder := f.role(card, entity.LibraryFolderRoleFitting, c)
	_, err = f.raw.Exec(`DELETE FROM fitting WHERE id = ?`, c)
	require.NoError(t, err)
	require.NoError(t, f.file(card))
	released := f.folderByID(cFolder.Id)
	require.Empty(t, released.Role)
	require.Zero(t, released.Card)
	require.Equal(t, cFolder.Parent, released.Parent)
}

func TestFilingNeverTakesAUserFolderName(t *testing.T) {
	f := newFx(t)
	lib := f.rep.Library()
	user, err := lib.CreateFolder(superCtx(), 0, "Resort "+f.tag, 0)
	require.NoError(t, err)

	first := f.card("RESORT "+f.tag, f.style(3), "Dress")
	second := f.card("resort "+f.tag, f.style(4), "Skirt")
	require.NoError(t, f.file(first))
	require.NoError(t, f.file(second))

	coll := f.folderByID(f.role(first, entity.LibraryFolderRoleItem, 0).Parent)
	require.NotEqual(t, user.Id, coll.Id)
	require.Equal(t, "resort "+f.tag+" (2)", coll.Name)
	require.Equal(t, coll.Id, f.role(second, entity.LibraryFolderRoleItem, 0).Parent,
		"cards of one collection share its folder, found by key, not by name")
	require.Equal(t, "Resort "+f.tag, f.folderByID(user.Id).Name, "the person's folder is untouched")

	// Two cards with the same item name: the second folder gets the suffix.
	third := f.card("resort "+f.tag, "", "")
	fourth := f.card("resort "+f.tag, "", "")
	require.NoError(t, f.file(third))
	require.NoError(t, f.file(fourth))
	require.Equal(t, entity.TechCardUntitledFolder, f.role(third, entity.LibraryFolderRoleItem, 0).Name)
	require.Equal(t, entity.TechCardUntitledFolder+" (2)", f.role(fourth, entity.LibraryFolderRoleItem, 0).Name)
}

func TestFilingRespectsManualMoves(t *testing.T) {
	f := newFx(t)
	ctx, lib := superCtx(), f.rep.Library()
	card := f.card("pre-fall "+f.tag, f.style(5), "Jacket")
	kept, unfiled := f.newMedia(), f.newMedia()
	f.cardMedia(card, kept, "moodboard")
	f.cardMedia(card, unfiled, "moodboard")
	require.NoError(t, f.file(card))

	picked, err := lib.CreateFolder(ctx, 0, "picked "+f.tag, 0)
	require.NoError(t, err)
	_, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: kept}}, picked.Id)
	require.NoError(t, err)
	_, err = lib.MoveItems(ctx, []entity.LibraryRef{{Source: entity.LibrarySourceMedia, Id: unfiled}}, 0)
	require.NoError(t, err)
	item := f.role(card, entity.LibraryFolderRoleItem, 0)
	_, err = lib.MoveFolder(ctx, item.Id, picked.Id)
	require.NoError(t, err, "a system folder may be moved")

	fresh := f.newMedia()
	f.cardMedia(card, fresh, "moodboard")
	_, err = f.raw.Exec(`UPDATE tech_card SET name = 'Field Jacket', collection = ? WHERE id = ?`, "fall "+f.tag, card)
	require.NoError(t, err)
	require.NoError(t, f.file(card))

	require.Equal(t, picked.Id, f.mediaFolder(kept), "a moved file is not moved back")
	require.Zero(t, f.mediaFolder(unfiled), "a file taken out of every folder stays out")
	moodboard := f.role(card, entity.LibraryFolderRoleMoodboard, 0)
	require.Equal(t, moodboard.Id, f.mediaFolder(fresh), "a new file lands in the moodboard folder, wherever it is")
	after := f.role(card, entity.LibraryFolderRoleItem, 0)
	require.Equal(t, picked.Id, after.Parent, "a moved item folder stays where the person put it")
	require.Equal(t, strings.ToLower(f.style(5))+" field jacket", after.Name)
	require.Equal(t, 1, f.countRole(card, entity.LibraryFolderRoleItem), "no second item folder")
}

func (f *fx) countRole(card int, role string) int {
	f.t.Helper()
	var n int
	require.NoError(f.t, f.raw.QueryRow(`SELECT COUNT(*) FROM library_folder WHERE tech_card_id = ? AND system_role = ?`,
		card, role).Scan(&n))
	return n
}

func TestFilingSharedMediaFirstCardWins(t *testing.T) {
	f := newFx(t)
	a := f.card("cruise "+f.tag, f.style(6), "Top")
	b := f.card("cruise "+f.tag, f.style(7), "Bottom")
	shared := f.newMedia()
	f.cardMedia(a, shared, "moodboard")
	f.cardMedia(b, shared, "moodboard")
	require.NoError(t, f.file(a))
	require.NoError(t, f.file(b))
	require.Equal(t, f.role(a, entity.LibraryFolderRoleMoodboard, 0).Id, f.mediaFolder(shared))
}

func TestFilingDeletedPatternMirrorStaysDeleted(t *testing.T) {
	f := newFx(t)
	card := f.card("knit "+f.tag, f.style(8), "Jumper")
	url, key := f.pattern(card, "back.dxf")
	require.NoError(t, f.file(card))
	m, ok := f.mirror(key)
	require.True(t, ok)

	keys, err := f.rep.Files().DeleteFile(superCtx(), m.Id)
	require.NoError(t, err, "a mirror row may be deleted while the card holds the version")
	require.NotContains(t, keys, key, "the pattern object is never handed to deletion")

	require.NoError(t, f.file(card))
	_, ok = f.mirror(key)
	require.False(t, ok, "a mirror row the person deleted is not created again")
	var n int
	require.NoError(t, f.raw.QueryRow(`SELECT COUNT(*) FROM tech_card_size_pattern WHERE tech_card_id = ? AND url = ?`,
		card, url).Scan(&n))
	require.Equal(t, 1, n, "the card's pattern version is untouched")
}

func TestFilingMirrorRowKeepsPatternObjectFromCleanup(t *testing.T) {
	f := newFx(t)
	card := f.card("denim "+f.tag, f.style(9), "Jeans")
	url, key := f.pattern(card, "leg.dxf")
	require.NoError(t, f.file(card))
	_, ok := f.mirror(key)
	require.True(t, ok)

	orphaned, err := f.rep.TechCards().DeleteTechCardAndListOrphanedPatternURLs(context.Background(), card)
	require.NoError(t, err)
	require.NotContains(t, orphaned, url, "the library mirror row still uses the object")
	_, ok = f.mirror(key)
	require.True(t, ok, "the mirror row outlives the card")
}

func TestSystemFolderGuards(t *testing.T) {
	f := newFx(t)
	ctx, lib := superCtx(), f.rep.Library()
	card := f.card("guard "+f.tag, f.style(10), "Coat")
	fit := f.fitting(card, "2026-09-01")
	require.NoError(t, f.file(card))
	item := f.role(card, entity.LibraryFolderRoleItem, 0)
	dxf := f.role(card, entity.LibraryFolderRoleDxf, 0)
	fitFolder := f.role(card, entity.LibraryFolderRoleFitting, fit)
	coll := f.folderByID(item.Parent)

	for _, id := range []int{item.Id, dxf.Id, fitFolder.Id, coll.Id} {
		_, err := lib.RenameFolder(ctx, id, "renamed "+f.tag)
		require.ErrorIs(t, err, entity.ErrFolderSystem, "rename of held folder %d", id)
		require.ErrorIs(t, lib.DeleteFolder(ctx, id), entity.ErrFolderSystem, "delete of held folder %d", id)
	}
	elsewhere, err := lib.CreateFolder(ctx, 0, "elsewhere "+f.tag, 0)
	require.NoError(t, err)
	_, err = lib.MoveFolder(ctx, item.Id, elsewhere.Id)
	require.NoError(t, err, "moving a system folder is allowed")
	_, err = lib.MoveFolder(ctx, dxf.Id, elsewhere.Id)
	require.NoError(t, err)
	_, err = lib.SetFolderLabels(ctx, item.Id, "blue", nil)
	require.NoError(t, err, "colouring a system folder is allowed")
	require.NoError(t, f.file(card))
	require.Equal(t, 1, f.countRole(card, entity.LibraryFolderRoleDxf), "a moved system folder is found, not duplicated")
	require.Equal(t, elsewhere.Id, f.role(card, entity.LibraryFolderRoleDxf, 0).Parent)

	// The fitting is gone: its folder is ordinary after the next filing.
	_, err = f.raw.Exec(`DELETE FROM fitting WHERE id = ?`, fit)
	require.NoError(t, err)
	require.NoError(t, f.file(card))
	_, err = lib.RenameFolder(ctx, fitFolder.Id, "first try "+f.tag)
	require.NoError(t, err)

	// The card is deleted: every folder of it is ordinary; the collection folder holds no card any more.
	_, err = f.rep.TechCards().DeleteTechCardAndListOrphanedPatternURLs(context.Background(), card)
	require.NoError(t, err)
	for _, id := range []int{item.Id, dxf.Id} {
		r := f.folderByID(id)
		require.Empty(t, r.Role)
		require.Zero(t, r.Card)
	}
	_, err = lib.RenameFolder(ctx, item.Id, "old coat "+f.tag)
	require.NoError(t, err)
	require.NoError(t, lib.DeleteFolder(ctx, dxf.Id))
	_, err = lib.RenameFolder(ctx, coll.Id, "old guard "+f.tag)
	require.NoError(t, err)
}

func TestFileRelatedFilesTheCardsARefPointsAt(t *testing.T) {
	f := newFx(t)
	files := f.rep.TechCardFiles()
	ctx := context.Background()

	byFitting := f.card("related "+f.tag, f.style(11), "A")
	fit := f.fitting(byFitting, "2026-08-01")
	require.NoError(t, files.FileRelated(ctx, entity.TechCardFilingRef{FittingId: fit}))
	require.NotZero(t, f.countFolders(byFitting))

	bySample := f.card("related "+f.tag, f.style(12), "B")
	smp := f.sample(bySample, 1)
	require.NoError(t, files.FileRelated(ctx, entity.TechCardFilingRef{SampleId: smp}))
	require.NotZero(t, f.countFolders(bySample))

	byTask := f.card("related "+f.tag, f.style(13), "C")
	taskFit := f.fitting(byTask, "2026-08-02")
	task := f.task(0, taskFit)
	require.NoError(t, files.FileRelated(ctx, entity.TechCardFilingRef{TaskId: task}))
	require.NotZero(t, f.countFolders(byTask), "a task on a fitting files the fitting's card")

	byPicture := f.card("related "+f.tag, f.style(14), "D")
	pic := f.designPicture(byPicture, f.newMedia())
	require.NoError(t, files.FileRelated(ctx, entity.TechCardFilingRef{DesignPictureId: pic}))
	require.NotZero(t, f.countFolders(byPicture))

	require.NoError(t, files.FileRelated(ctx, entity.TechCardFilingRef{TechCardId: 987654321, TaskId: 987654321}),
		"refs that point nowhere are skipped")
}

func TestFilingSkipsSystemCards(t *testing.T) {
	f := newFx(t)
	card := f.card("system "+f.tag, f.style(15), "Template")
	_, err := f.raw.Exec(`UPDATE tech_card SET create_request_id = ? WHERE id = ?`,
		entity.TechCardSystemKeyPrefix+"filing-"+f.tag, card)
	require.NoError(t, err)
	require.NoError(t, f.file(card))
	require.Zero(t, f.countFolders(card))
}
