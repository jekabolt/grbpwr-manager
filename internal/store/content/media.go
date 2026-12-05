package content

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// normalizedContentHash reduces a content hash to its one canonical spelling — lowercase
// hex, no surrounding blanks — or to SQL NULL when there is nothing to store.
//
// Both ends go through this, so a hash written by an upload and a hash looked up from an
// archive manifest can only ever differ by their bytes, not by their casing. Doing it on
// exactly one side would be worse than doing it on neither: the column's collation is
// case-insensitive, so a mismatch introduced here would hide until the day the column moves
// to a binary collation and every de-duplication silently stops matching.
func normalizedContentHash(h sql.NullString) any {
	if !h.Valid {
		return nil
	}
	v := strings.ToLower(strings.TrimSpace(h.String))
	if v == "" {
		return nil
	}
	return v
}

// addMediaQuery and findMediaByContentHashQuery are package-level so a test can bind them
// without a database. sqlx's named-parameter scanner walks the raw text and does not skip
// comments or string literals, so a stray ':' turns into an empty bind name and the query
// dies at runtime, not at compile time — the same trap already guarded for mediaUsageQuery.
const addMediaQuery = `INSERT INTO media (
		full_size, full_size_width, full_size_height,
		compressed, compressed_width, compressed_height,
		thumbnail, thumbnail_width, thumbnail_height, blur_hash,
		content_hash, pixel_preview
	) VALUES (
		:fullSize, :fullSizeWidth, :fullSizeHeight,
		:compressed, :compressedWidth, :compressedHeight,
		:thumbnail, :thumbnailWidth, :thumbnailHeight, :blurHash,
		:contentHash, :pixelPreview
	);`

// setMediaLibraryMetaQuery fills the library metadata of a media row (0483) without ever
// overwriting: a dedup hit on an existing row keeps the first uploader's name, size, uploader and
// source sha. NULL arguments leave the column as it is.
const setMediaLibraryMetaQuery = `UPDATE media SET
		lib_file_name = COALESCE(lib_file_name, :fileName),
		lib_size_bytes = COALESCE(lib_size_bytes, :sizeBytes),
		lib_uploaded_by_id = COALESCE(lib_uploaded_by_id, :uploadedById),
		lib_source_sha256 = COALESCE(lib_source_sha256, :sourceSha256)
	WHERE id = :id`

// SetMediaLibraryMeta records upload metadata for the library list. It writes only name, size,
// uploader and source sha (kind is generated, the folder belongs to MoveLibraryItems) and never
// overwrites a value already set. A missing row is not an error: the update simply matches nothing.
func (s *Store) SetMediaLibraryMeta(ctx context.Context, id int, m entity.MediaLibraryMeta) error {
	err := storeutil.ExecNamed(ctx, s.DB, setMediaLibraryMetaQuery, map[string]any{
		"id":           id,
		"fileName":     nullIfBlank(m.FileName),
		"sizeBytes":    m.SizeBytes,
		"uploadedById": m.UploadedById,
		"sourceSha256": nullIfBlank(m.SourceSha256),
	})
	if err != nil {
		return fmt.Errorf("failed to set media library meta: %w", err)
	}
	return nil
}

// nullIfBlank binds an empty string as SQL NULL, so a blank name or sha never fills the column.
func nullIfBlank(v sql.NullString) sql.NullString {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return sql.NullString{}
	}
	return v
}

// listMediaMissingPixelPreviewQuery is the pixel-preview backfill's work list (0488). Keyset paging by
// id, so a row whose preview cannot be computed (dead URL, undecodable) stays NULL and is passed over
// instead of being returned forever. The thumbnail extension decides raster-ness exactly like lib_kind
// does (video.go writes the video URL into thumbnail; a model's thumbnail is a raster preview and IS
// a candidate; an SVG thumbnail cannot be decoded here).
const listMediaMissingPixelPreviewQuery = `SELECT id, thumbnail FROM media
	WHERE pixel_preview IS NULL
		AND id > :afterId
		AND thumbnail <> ''
		AND LOWER(SUBSTRING_INDEX(thumbnail, '.', -1)) NOT IN ('mp4', 'webm', 'svg', 'glb')
	ORDER BY id
	LIMIT :limit`

// setMediaPixelPreviewQuery never overwrites: an upload that already wrote its preview wins, and a
// second backfill run is a no-op.
const setMediaPixelPreviewQuery = `UPDATE media SET pixel_preview = :preview
	WHERE id = :id AND pixel_preview IS NULL`

// ListMediaMissingPixelPreview returns up to limit raster media rows with id > afterID and no
// pixel_preview, by id.
func (s *Store) ListMediaMissingPixelPreview(ctx context.Context, afterID, limit int) ([]entity.MediaPixelPreviewCandidate, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := storeutil.QueryListNamed[entity.MediaPixelPreviewCandidate](ctx, s.DB,
		listMediaMissingPixelPreviewQuery, map[string]any{"afterId": afterID, "limit": limit})
	if err != nil {
		return nil, fmt.Errorf("failed to list media missing pixel preview: %w", err)
	}
	return rows, nil
}

// SetMediaPixelPreview fills pixel_preview of one row while it is still NULL.
func (s *Store) SetMediaPixelPreview(ctx context.Context, id int, preview string) (bool, error) {
	if strings.TrimSpace(preview) == "" {
		return false, nil
	}
	n, err := storeutil.ExecNamedRows(ctx, s.DB, setMediaPixelPreviewQuery, map[string]any{
		"id":      id,
		"preview": preview,
	})
	if err != nil {
		return false, fmt.Errorf("failed to set media pixel preview: %w", err)
	}
	return n > 0, nil
}

// replaceMediaPictureQuery puts a new picture into an existing row (ReplaceMediaPicture: a rotated
// photo). Everything that says WHERE the row lives and WHAT it is called — id, created_at, folder,
// file name, uploader, colour, topics — stays. Only the picture columns move.
//
// lib_source_sha256 is assigned FIRST, on purpose: MySQL evaluates single-table SET assignments left
// to right, so here content_hash is still the OLD hash. A library file that is this photo's twin by
// content hash (fileHasMediaTwinSQL) would otherwise stop matching the moment the hash changes and
// come back into the grid as a second tile with the old picture; pinning the old hash as the
// source sha keeps it the one item it was. A row that already has a source sha keeps it.
const replaceMediaPictureQuery = `UPDATE media SET
		lib_source_sha256 = COALESCE(lib_source_sha256, content_hash),
		full_size = :fullSize, full_size_width = :fullSizeWidth, full_size_height = :fullSizeHeight,
		compressed = :compressed, compressed_width = :compressedWidth, compressed_height = :compressedHeight,
		thumbnail = :thumbnail, thumbnail_width = :thumbnailWidth, thumbnail_height = :thumbnailHeight,
		blur_hash = :blurHash, content_hash = :contentHash, pixel_preview = :pixelPreview
	WHERE id = :id`

// ReplaceMediaPicture rewrites the picture columns of row id with media. A missing row is
// entity.ErrMediaNotFound (in teams mode another team's id is missing too: each team has its own
// database).
func (s *Store) ReplaceMediaPicture(ctx context.Context, id int, media *entity.MediaItem) error {
	n, err := storeutil.ExecNamedRows(ctx, s.DB, replaceMediaPictureQuery, map[string]any{
		"id":               id,
		"fullSize":         media.FullSizeMediaURL,
		"fullSizeWidth":    media.FullSizeWidth,
		"fullSizeHeight":   media.FullSizeHeight,
		"compressed":       media.CompressedMediaURL,
		"compressedWidth":  media.CompressedWidth,
		"compressedHeight": media.CompressedHeight,
		"thumbnail":        media.ThumbnailMediaURL,
		"thumbnailWidth":   media.ThumbnailWidth,
		"thumbnailHeight":  media.ThumbnailHeight,
		"blurHash":         media.BlurHash,
		"contentHash":      normalizedContentHash(media.ContentHash),
		"pixelPreview":     nullIfBlank(media.PixelPreview),
	})
	if err != nil {
		return fmt.Errorf("failed to replace media picture: %w", err)
	}
	if n == 0 {
		return entity.ErrMediaNotFound
	}
	return nil
}

const findMediaByContentHashQuery = `SELECT * FROM media WHERE content_hash = :hash LIMIT 1`

// AddMedia adds a new media item to the database.
func (s *Store) AddMedia(ctx context.Context, media *entity.MediaItem) (int, error) {
	id, err := storeutil.ExecNamedLastId(ctx, s.DB, addMediaQuery, map[string]any{
		"fullSize":         media.FullSizeMediaURL,
		"fullSizeWidth":    media.FullSizeWidth,
		"fullSizeHeight":   media.FullSizeHeight,
		"compressed":       media.CompressedMediaURL,
		"compressedWidth":  media.CompressedWidth,
		"compressedHeight": media.CompressedHeight,
		"thumbnail":        media.ThumbnailMediaURL,
		"thumbnailWidth":   media.ThumbnailWidth,
		"thumbnailHeight":  media.ThumbnailHeight,
		"blurHash":         media.BlurHash,
		// sql.NullString carries the difference that matters: an invalid one binds SQL NULL
		// ("not computed"), never the empty string. An empty-string hash would be a real
		// value that every other empty-string hash matches, and de-duplication would then
		// happily fuse unrelated files.
		"contentHash": normalizedContentHash(media.ContentHash),
		// Empty binds NULL: the backfill selects rows WHERE pixel_preview IS NULL.
		"pixelPreview": nullIfBlank(media.PixelPreview),
	})
	if err != nil {
		return id, fmt.Errorf("failed to add media: %w", err)
	}
	return id, nil
}

// GetMediaById retrieves a media item by its ID.
func (s *Store) GetMediaById(ctx context.Context, id int) (*entity.MediaFull, error) {
	query := `SELECT * FROM media WHERE id = :id`
	media, err := storeutil.QueryNamedOne[entity.MediaFull](ctx, s.DB, query, map[string]any{
		"id": id,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get media: %w", err)
	}
	return &media, nil
}

// GetMediaByIds retrieves multiple media items in a single query, returned as a
// map keyed by id. Ids with no matching row are simply absent from the map.
// Used to batch-load hero media instead of issuing one SELECT per reference.
func (s *Store) GetMediaByIds(ctx context.Context, ids []int) (map[int]entity.MediaFull, error) {
	if len(ids) == 0 {
		return map[int]entity.MediaFull{}, nil
	}
	rows, err := storeutil.QueryListNamed[entity.MediaFull](ctx, s.DB,
		`SELECT * FROM media WHERE id IN (:ids)`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("failed to get media by ids: %w", err)
	}
	out := make(map[int]entity.MediaFull, len(rows))
	for _, m := range rows {
		out[m.Id] = m
	}
	return out, nil
}

// FindMediaByContentHash answers the only question de-duplication asks: "is a file with
// exactly these bytes already in media?" It returns (nil, nil) when the answer is no —
// absence is the ordinary outcome on a fresh import, not a failure, and making the caller
// unwrap sql.ErrNoRows on the common path is how not-found ends up mistaken for broken.
//
// An empty hash short-circuits without touching the database. It has to: rows written
// before migration 0336 carry NULL, and an empty-string comparison would neither match them nor
// mean anything — but it would still cost a query per archive file.
//
// LIMIT 1 with no ORDER BY is deliberate. The column is intentionally not unique (the same
// file legitimately sits in media several times), and every row that matches describes the
// same bytes, so any one of them is as good an answer as another; asking for an order would
// buy nothing and cost a sort.
func (s *Store) FindMediaByContentHash(ctx context.Context, hash string) (*entity.MediaFull, error) {
	h := strings.ToLower(strings.TrimSpace(hash))
	if h == "" {
		return nil, nil
	}
	rows, err := storeutil.QueryListNamed[entity.MediaFull](ctx, s.DB,
		findMediaByContentHashQuery, map[string]any{"hash": h})
	if err != nil {
		return nil, fmt.Errorf("failed to find media by content hash: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// deleteMediaByIdQuery is shared by the unconditional delete and the conditional one below, so
// the two can never come to mean different things.
const deleteMediaByIdQuery = `DELETE FROM media WHERE id = :id`

// lockMediaRowQuery pins the row the decision below is about, before the decision is taken.
//
// It locks the PARENT row rather than the referencing tables, which is the cheap way to hold off
// an adopter that has not inserted yet: InnoDB checks a foreign key by taking a shared lock on
// the parent record, and an exclusive lock held here makes that check wait.
//
// MEASURED, NOT ASSUMED: it is a second line of defence, not the only one. The store's write
// transactions run SERIALIZABLE (store.Tx), where a plain SELECT is already a locking read — so
// the usage check below blocks on an adopter's uncommitted row by itself, and deleting this line
// does NOT turn TestDeleteMediaIfUnusedDecidesUnderTheLockNotBeforeIt red. That is exactly why
// the line stays: without it the guarantee would rest silently on an isolation level chosen
// elsewhere, and the day someone lowers it, nothing here would say so.
const lockMediaRowQuery = `SELECT id FROM media WHERE id = :id FOR UPDATE`

// DeleteMediaById deletes a media item by its ID.
func (s *Store) DeleteMediaById(ctx context.Context, id int) error {
	err := storeutil.ExecNamed(ctx, s.DB, deleteMediaByIdQuery, map[string]any{
		"id": id,
	})
	if err != nil {
		return fmt.Errorf("failed to delete media: %w", err)
	}
	return nil
}

// DeleteMediaByIdIfUnused deletes a media row only if nothing in the database references it,
// and decides that under one lock. It reports whether the row went, and — when it did not —
// exactly who kept it.
//
// WHY THE CONDITION CANNOT BE LEFT TO THE FOREIGN KEYS. The obvious reading — "a reference
// makes the FK refuse the delete" — is true of most of these columns and false of exactly the
// ones that matter. Several are ON DELETE SET NULL: tech_card_callout.media_id (0067),
// fitting_callout.media_id (0092), product.swatch_media_id (0151), material.image_id (0184),
// product_lab_dip_round.swatch_media_id (0212). Against those a DELETE does not fail — it
// succeeds, and a live card's picture quietly becomes NULL. So a caller that must not take a
// picture away from somebody else has to ASK, and the asking has to happen where the answer
// cannot change between being given and being used.
//
// WHY THE ANSWER COMES FROM THE USAGE REGISTRY. mediaUsageOn is the same query the media
// library's "where is this used" RPC runs. One list of columns, one place to update when a new
// foreign key lands — the alternative is two lists that agree until they do not.
//
// A MISSING ROW COUNTS AS DELETED. Nothing references it and nothing can, so the caller's
// follow-up (dropping the objects that backed it) is exactly right; this also keeps the method
// as forgiving of a repeated call as the unconditional delete above.
//
// Opens its own transaction: it is a decision plus a write, and the two are the same act.
func (s *Store) DeleteMediaByIdIfUnused(ctx context.Context, id int) (bool, []entity.MediaUsageRef, error) {
	var deleted bool
	var refs []entity.MediaUsageRef
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// The callback is re-run on a deadlock (store.Tx retries), so each attempt starts from
		// a blank verdict instead of inheriting the one the rolled-back attempt reached.
		deleted, refs = false, nil

		// QueryScalarListNamed, not QueryListNamed: the latter scans through sqlx's struct
		// mapper, which panics on a non-struct the moment a row actually comes back.
		locked, err := storeutil.QueryScalarListNamed[int](ctx, rep.DB(), lockMediaRowQuery,
			map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to lock media row %d: %w", id, err)
		}
		if len(locked) == 0 {
			deleted = true
			return nil
		}

		usage, err := mediaUsageOn(ctx, rep.DB(), []int{id})
		if err != nil {
			return fmt.Errorf("failed to check media usage for %d: %w", id, err)
		}
		if len(usage[id]) > 0 {
			refs = usage[id]
			return nil
		}

		if err := storeutil.ExecNamed(ctx, rep.DB(), deleteMediaByIdQuery,
			map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to delete unused media %d: %w", id, err)
		}
		deleted = true
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return deleted, refs, nil
}

// ListMediaPaged retrieves a paginated list of media items. The id tie-breaker makes
// pagination deterministic when several items share the same creation timestamp.
func (s *Store) ListMediaPaged(ctx context.Context, limit, offset int, orderFactor entity.OrderFactor) ([]entity.MediaFull, error) {
	if limit <= 0 || offset < 0 {
		return nil, fmt.Errorf("invalid pagination parameters")
	}

	direction := orderFactor.String()
	query := fmt.Sprintf(`SELECT * FROM media ORDER BY created_at %s, id %s LIMIT :limit OFFSET :offset`, direction, direction)
	mediaPage, err := storeutil.QueryListNamed[entity.MediaFull](ctx, s.DB, query, map[string]any{
		"limit":  limit,
		"offset": offset,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get media: %w", err)
	}

	return mediaPage, nil
}

// ListMediaMonths returns media counts by UTC calendar month, newest first.
func (s *Store) ListMediaMonths(ctx context.Context) ([]entity.MonthCount, error) {
	const query = `SELECT YEAR(created_at) y, MONTH(created_at) m, COUNT(*) c
		FROM media
		GROUP BY y, m
		ORDER BY y DESC, m DESC`

	months, err := storeutil.QueryListNamed[entity.MonthCount](ctx, s.DB, query, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list media months: %w", err)
	}
	return months, nil
}

const mediaFacetUsageChunkSize = 500

type mediaFacetSource struct {
	Id                int    `db:"id"`
	ThumbnailMediaURL string `db:"thumbnail"`
	ThumbnailWidth    int    `db:"thumbnail_width"`
	ThumbnailHeight   int    `db:"thumbnail_height"`
}

type mediaFacetKey struct {
	IsVideo bool
	Width   int
	Height  int
	InUse   bool
}

// ListMediaFacets counts the whole media library by the fields the client's filter rail needs.
//
// InUse is deliberately obtained from mediaUsageOn rather than from a second, cheaper-looking
// query. That helper is the single definition shared with GetMediaUsage and includes both the
// relational reference registry and media ids embedded in owned JSON documents. Batches use the
// same 500-id ceiling as the RPC: the registry repeats the id bind in every UNION branch, so an
// unbounded library would eventually exceed MySQL's prepared-statement placeholder limit.
func (s *Store) ListMediaFacets(ctx context.Context) ([]entity.MediaFacetRow, int, error) {
	media, err := storeutil.QueryListNamed[mediaFacetSource](ctx, s.DB,
		`SELECT id, thumbnail, thumbnail_width, thumbnail_height FROM media`, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list media facet sources: %w", err)
	}
	if len(media) == 0 {
		return []entity.MediaFacetRow{}, 0, nil
	}

	inUse := make(map[int]struct{}, len(media))
	for start := 0; start < len(media); start += mediaFacetUsageChunkSize {
		end := min(start+mediaFacetUsageChunkSize, len(media))
		ids := make([]int, 0, end-start)
		for _, m := range media[start:end] {
			ids = append(ids, m.Id)
		}
		usage, err := mediaUsageOn(ctx, s.DB, ids)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to list media facet usage: %w", err)
		}
		for id, refs := range usage {
			if len(refs) > 0 {
				inUse[id] = struct{}{}
			}
		}
	}

	counts := make(map[mediaFacetKey]int)
	for _, m := range media {
		_, used := inUse[m.Id]
		key := mediaFacetKey{
			IsVideo: mediaThumbnailIsVideo(m.ThumbnailMediaURL),
			Width:   m.ThumbnailWidth,
			Height:  m.ThumbnailHeight,
			InUse:   used,
		}
		counts[key]++
	}

	rows := make([]entity.MediaFacetRow, 0, len(counts))
	for key, count := range counts {
		rows = append(rows, entity.MediaFacetRow{
			IsVideo: key.IsVideo,
			Width:   key.Width,
			Height:  key.Height,
			InUse:   key.InUse,
			Count:   count,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].IsVideo != rows[j].IsVideo {
			return !rows[i].IsVideo
		}
		if rows[i].Width != rows[j].Width {
			return rows[i].Width < rows[j].Width
		}
		if rows[i].Height != rows[j].Height {
			return rows[i].Height < rows[j].Height
		}
		return !rows[i].InUse && rows[j].InUse
	})
	return rows, len(media), nil
}

// mediaThumbnailIsVideo matches admin-client's isVideo(thumbnail URL): take the characters after
// the final dot, lowercase them, and consult filterExtensionToContentType. That map has exactly two
// video extensions today, mp4 and webm; query strings are intentionally not stripped by the client.
func mediaThumbnailIsVideo(mediaURL string) bool {
	dot := strings.LastIndexByte(mediaURL, '.')
	if dot < 0 || dot == len(mediaURL)-1 {
		return false
	}
	switch strings.ToLower(mediaURL[dot+1:]) {
	case "mp4", "webm":
		return true
	default:
		return false
	}
}
