package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxPatternFilename bounds the echoed/stored original pattern filename (mirrors the
// tech_card_size_pattern.filename / fitting_pattern.filename VARCHAR(255) columns).
const maxPatternFilename = 255

// maxMediaUsageIds bounds one usage lookup. The batch fans out to one placeholder per id per
// registry entry (twenty-one tables after the DESIGN band, 0340/0342/0343), so an unbounded request
// would build a statement with tens of thousands of binds. A library page is ~50 tiles; 500 leaves
// generous headroom while keeping the widest statement near 10.5k placeholders, well under MySQL's
// limit.
const maxMediaUsageIds = 500

// UploadContentImage stores a picture in the media library by one of two routes, chosen by
// preserve_original.
//
// The ordinary route re-encodes the payload into a fresh full-size WebP. That is right for a
// catalogue photograph and wrong for a document: it changes the bytes, so media.content_hash stops
// being the hash of the file the human has, and a flat sketch prints as a re-encode of itself.
//
// preserve_original takes the verbatim route instead (UploadContentImageVerbatim, already in
// production behind the tech-card archive import): the full-size object IS the payload, and the
// smaller variants are derived from it. The promise is EXACT, not general — JPEG, PNG, WebP and
// GIF are stored byte for byte, and everything else is refused rather than quietly re-encoded
// under a flag that says the opposite (see uploadContentImageVerbatim).
func (s *Server) UploadContentImage(ctx context.Context, req *pb_admin.UploadContentImageRequest) (*pb_admin.UploadContentImageResponse, error) {
	fileName, err := uploadFileName(req.GetFileName())
	if err != nil {
		return nil, err
	}
	if req.GetPreserveOriginal() {
		return s.uploadContentImageVerbatim(ctx, req.GetRawB64Image(), fileName)
	}
	m, err := s.bucket.UploadContentImage(ctx, req.RawB64Image, s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content image",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to upload image: %v", err)
	}
	size, sha := dataURLSizeAndSha(req.GetRawB64Image())
	s.recordUploadMeta(ctx, m, fileName, size, sha)
	return &pb_admin.UploadContentImageResponse{
		Media: m,
	}, nil
}

// ReplaceMediaPicture puts a new picture into an existing media row: the library's rotate saves the
// turned photo over itself instead of adding a copy (owner, 05.12). The bytes take the ordinary
// UploadContentImage route (re-encode, three variants, new object keys) and the row's picture
// columns are rewritten in place, so the id — and every card, fitting, model and product pointing
// at it — stays, with its folder, name, colour and topics. The old objects stay in the bucket.
//
// Only a raster image row: a video, an SVG or a model has no picture to turn, and swapping it for a
// raster would silently change what the row is. Teams mode needs no extra gate: each team has its
// own database, so another team's id is simply not found.
func (s *Server) ReplaceMediaPicture(ctx context.Context, req *pb_admin.ReplaceMediaPictureRequest) (*pb_admin.ReplaceMediaPictureResponse, error) {
	if req.GetMediaId() <= 0 {
		return nil, status.Errorf(codes.InvalidArgument, "media id must be positive, got %d", req.GetMediaId())
	}
	if req.GetRawB64Image() == "" {
		return nil, status.Error(codes.InvalidArgument, "image payload is empty")
	}
	id := int(req.GetMediaId())
	current, err := s.repo.Media().GetMediaById(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "media not found")
		}
		slog.Default().ErrorContext(ctx, "can't load media to replace", slog.Int("id", id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't load media")
	}
	if current.Kind != "" && current.Kind != "image" {
		return nil, status.Errorf(codes.FailedPrecondition, "only a picture can be replaced, this media is a %s", current.Kind)
	}

	m, err := s.bucket.ReplaceContentImage(ctx, id, req.GetRawB64Image(), s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		if errors.Is(err, entity.ErrMediaNotFound) {
			return nil, status.Error(codes.NotFound, "media not found")
		}
		slog.Default().ErrorContext(ctx, "can't replace media picture", slog.Int("id", id), slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "failed to replace picture: %v", err)
	}

	// The hero keeps a resolved copy of its media; refresh it like a delete does. Best effort: the
	// row is already rewritten, and a stale hero picture is not a reason to report the turn failed.
	if err := s.repo.Hero().RefreshHero(ctx); err != nil {
		slog.Default().WarnContext(ctx, "media picture replaced but hero not refreshed", slog.Int("id", id), slog.String("err", err.Error()))
	}

	// Answer with the row as stored (created_at and the rest), falling back to what the bucket built.
	if fresh, err := s.repo.Media().GetMediaById(ctx, id); err == nil {
		return &pb_admin.ReplaceMediaPictureResponse{Media: dto.ConvertEntityToCommonMedia(fresh)}, nil
	}
	return &pb_admin.ReplaceMediaPictureResponse{Media: m}, nil
}

// uploadContentImageVerbatim is the preserve_original branch.
//
// WHY THE PAYLOAD IS DECODED HERE. The verbatim method takes the raw bytes — it has no base64
// envelope to unwrap, because its production caller (the archive import) hands it bytes out of a
// ZIP. The transport of this RPC is a data URL, so the envelope has to come off on this side.
//
// WHY THE FORMAT IS CHECKED HERE TOO. The bucket sniffs the bytes again and refuses what it cannot
// store verbatim — it is the authority, and this gate does not try to replace it. But its refusal
// is a bare error, and mapping every bucket error to Internal would present "HEIC has no verbatim
// path" as a server fault: the operator would be told something went wrong instead of being told
// what to do. So the ONE case a person can act on is named here, in the caller's own terms, and
// with the remedy (drop the flag and get a re-encoded copy). tcflSniffMedia is reused rather than
// re-written: it already mirrors the bucket's sniffer for exactly this kind of routing decision,
// and an `ftyp` box — HEIC, AVIF, mp4 — is ambiguous to it, which is precisely the answer wanted
// here, since none of the three has a verbatim path.
func (s *Server) uploadContentImageVerbatim(ctx context.Context, rawB64Image, fileName string) (*pb_admin.UploadContentImageResponse, error) {
	raw, declared, err := rawImageFromDataURL(rawB64Image)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	return s.uploadContentImageVerbatimRaw(ctx, raw, declared, fileName)
}

// uploadContentImageVerbatimRaw is the verbatim branch once the bytes are in hand: the data URL of
// the RPC above, or a direct upload's staged object (direct_upload.go). declared names the payload
// in the refusal only.
func (s *Server) uploadContentImageVerbatimRaw(ctx context.Context, raw []byte, declared, fileName string) (*pb_admin.UploadContentImageResponse, error) {
	if family, _ := tcflSniffMedia(raw); family != tcflFamilyImage {
		return nil, status.Errorf(codes.InvalidArgument,
			"preserve_original stores JPEG, PNG, WebP and GIF byte for byte; %s has no verbatim path "+
				"(HEIC in particular) — resend without preserve_original to store a re-encoded copy",
			verbatimPayloadName(declared))
	}

	m, err := s.bucket.UploadContentImageVerbatim(ctx, raw, s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content image verbatim",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to upload image: %v", err)
	}
	s.recordUploadMeta(ctx, m, fileName, int64(len(raw)), sha256Hex(raw))
	return &pb_admin.UploadContentImageResponse{
		Media: m,
	}, nil
}

// rawImageFromDataURL unwraps "data:[mediatype];base64,[data]" into the bytes it carries plus the
// mediatype the CLIENT declared.
//
// The declared type is returned for the refusal message ONLY and never routes anything: what the
// payload is gets decided by its magic bytes, here and again inside the bucket. The envelope is
// the same one the re-encoding path accepts (bucket.getB64ImageFromString), so switching
// preserve_original on does not also change what a client has to send.
//
// The size ceiling is left to the bucket, which applies it to the decoded bytes a moment later;
// what reaches this function is already bounded by the transport (grpcMaxRecvMsgSize, and the
// REST route's own body cap).
func rawImageFromDataURL(rawB64Image string) ([]byte, string, error) {
	head, payload, ok := strings.Cut(rawB64Image, ";base64,")
	if !ok {
		return nil, "", fmt.Errorf("invalid base64 image format: expected 'data:[mediatype];base64,[data]'")
	}
	_, declared, _ := strings.Cut(head, ":")
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payload))
	if err != nil {
		return nil, "", fmt.Errorf("invalid base64 payload: %v", err)
	}
	if len(raw) == 0 {
		return nil, "", fmt.Errorf("image payload is empty")
	}
	return raw, declared, nil
}

// verbatimPayloadName is how the refusal above refers to the payload: by the type the client put
// on it when there is one, and impersonally when there is not. An unbounded label is never echoed
// back — a mediatype is a short token, and a client is free to put anything in that slot.
func verbatimPayloadName(declared string) string {
	ct := strings.ToLower(strings.TrimSpace(declared))
	if ct == "" || len(ct) > 64 || strings.ContainsAny(ct, "\n\r") {
		return "this payload"
	}
	return ct
}

// UploadContentVideo
func (s *Server) UploadContentVideo(ctx context.Context, req *pb_admin.UploadContentVideoRequest) (*pb_admin.UploadContentVideoResponse, error) {
	fileName, err := uploadFileName(req.GetFileName())
	if err != nil {
		return nil, err
	}
	media, err := s.bucket.UploadContentVideo(ctx, req.GetRaw(), s.bucket.GetBaseFolder(), bucket.GetMediaName(), req.ContentType)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content video",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to upload video: %v", err)
	}
	s.recordUploadMeta(ctx, media, fileName, int64(len(req.GetRaw())), sha256Hex(req.GetRaw()))
	return &pb_admin.UploadContentVideoResponse{
		Media: media,
	}, nil
}

// UploadPattern uploads a raw cut pattern (выкройка) file — PDF or DXF, sniffed from the
// bytes — and returns its url. The file is stored in object storage (not the media
// library) and referenced by tech-card per-size patterns and fitting iteration patterns;
// the object extension (.pdf / .dxf) carries the file type.
func (s *Server) UploadPattern(ctx context.Context, req *pb_admin.UploadPatternRequest) (*pb_admin.UploadPatternResponse, error) {
	if len(req.GetFilename()) > maxPatternFilename {
		return nil, status.Errorf(codes.InvalidArgument, "filename must be at most %d characters", maxPatternFilename)
	}
	url, sizeBytes, err := s.bucket.UploadPatternFile(ctx, req.GetRaw(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload pattern file",
			slog.String("err", err.Error()),
		)
		// A rejected payload (empty / too large / not a PDF or DXF) is the client's
		// fault; anything else (e.g. an S3 PutObject failure) is an internal error.
		code := codes.Internal
		if errors.Is(err, bucket.ErrInvalidPattern) {
			code = codes.InvalidArgument
		}
		return nil, status.Errorf(code, "failed to upload pattern: %v", err)
	}
	return &pb_admin.UploadPatternResponse{
		Url:       url,
		Filename:  req.GetFilename(),
		SizeBytes: sizeBytes,
	}, nil
}

// UploadContentVector uploads a vector file (SVG) into the media library — the same shelf, and
// the same MediaFull answer, as UploadContentImage and UploadContentVideo (owner decision
// 2026-08-30: the vector goes to the media storage, where the pictures and videos live, not to
// the files library).
//
// The handler is deliberately thin: the gate that must not move lives in
// bucket.UploadContentNonRaster, which inspects the bytes (svgcheck.InspectSVG refuses active
// content, declared XML entities, not-XML, and a raster wearing a vector's name) BEFORE anything
// lands on our own public host, and files the row the way a video's is filed — one verbatim
// object, three url slots. The content type is fixed by the verb, not read from the request:
// this door stores image/svg+xml and nothing else, so a client cannot talk its way into the GLB
// branch of the non-raster path.
//
// Error split is UploadPattern's, for the same reason: a refused payload (empty, oversized, not
// a safe SVG) is the client's fault — InvalidArgument, with the inspector's own words — while an
// S3 or DB failure is Internal.
func (s *Server) UploadContentVector(ctx context.Context, req *pb_admin.UploadContentVectorRequest) (*pb_admin.UploadContentVectorResponse, error) {
	fileName, err := uploadFileName(req.GetFileName())
	if err != nil {
		return nil, err
	}
	media, err := s.bucket.UploadContentNonRaster(ctx, req.GetRaw(), "image/svg+xml", s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content vector",
			slog.String("err", err.Error()),
		)
		code := codes.Internal
		if errors.Is(err, bucket.ErrInvalidNonRaster) {
			code = codes.InvalidArgument
		}
		return nil, status.Errorf(code, "failed to upload vector: %v", err)
	}
	s.recordUploadMeta(ctx, media, fileName, int64(len(req.GetRaw())), sha256Hex(req.GetRaw()))
	return &pb_admin.UploadContentVectorResponse{
		Media: media,
	}, nil
}

// UploadContentModel uploads a 3D model (glTF binary, .glb) into the media library — the same
// shelf and the same MediaFull answer as UploadContentImage, UploadContentVideo and
// UploadContentVector (owner, round 16, E-13: «в 3D в 3D MODELS OF THIS CARD добавь возможность
// загрузить свою 3d модель»).
//
// ⚠ IT IS A SECOND THIN HANDLER RATHER THAN A content_type PARAMETER ON THE VECTOR ONE, and the
// reason is written on that verb: «the content type is fixed by the verb, not read from the
// request: this door stores image/svg+xml and nothing else, so a client cannot talk its way into
// the GLB branch of the non-raster path». Adding a type field would reopen exactly that, in both
// directions — an SVG could be pushed through the GLB branch and skip svgcheck.InspectSVG, which is
// a security boundary and not a formality. One verb per content type keeps the routing decision on
// this side of the wire.
//
// The gate that must not move is bucket.UploadContentNonRaster's: checkGLB reads the container
// header and refuses anything that is not a glTF binary, or that DECLARES MORE BYTES THAN ARRIVED
// — a truncated download, which opens in nothing while looking like a successful upload. Trailing
// bytes after a complete container are deliberately accepted (see checkGLB's own comment: refusing
// them would fail a 3D run already paid for), so "the header matches the payload" is not what is
// promised and must not be written down as if it were.
//
// ⚠ WHAT ACTUALLY STOPS A BIG MODEL IS THE TRANSPORT, AND THE BUCKET'S CEILING IS UNREACHABLE FROM
// HERE. Measured, in the order they bite: raw ≲ 50 MiB reaches this function; ~50…54 MiB dies at
// grpcMaxRecvMsgSize with a bare ResourceExhausted; ≳ 54 MiB dies even earlier, at
// maxAdminJSONBodyBytes (72 MiB of base64 = 54 MiB of model), as an HTTP 400. The bucket's 64 MiB
// is therefore never reached over REST — it exists for the worker's own in-process downloads,
// which do not cross this gateway. No constant is written here for the effective limit: one
// question with two written answers is how they come to disagree.
//
// Error split is UploadContentVector's, for its reason: a refused payload (empty, oversized, not a
// GLB) is the client's fault — InvalidArgument, with the checker's own words — while an S3 or DB
// failure is Internal.
//
// NOTHING IS SPENT HERE. No generator is called; this verb puts bytes on a shelf. Filing them onto
// a card is RegisterDesignUpload's job, with `kind: "threed"`, and that verb charges nothing either.
//
// THE PREVIEW RIDES IN THE SAME CALL (round 18, D-29), and the content type is no longer named
// here at all: the bucket's model door stores model/gltf-binary and nothing else by construction,
// which is a stronger form of the «one verb, one type» rule than a literal a copy could get wrong.
// An empty preview is the old door — a row whose three url slots are the .glb; a preview makes the
// thumbnail and compressed slots a real picture. The preview's refusals wrap the same sentinel as
// the model's, so a bad preview is the client's fault (InvalidArgument) exactly as a bad model is.
func (s *Server) UploadContentModel(ctx context.Context, req *pb_admin.UploadContentModelRequest) (*pb_admin.UploadContentModelResponse, error) {
	fileName, err := uploadFileName(req.GetFileName())
	if err != nil {
		return nil, err
	}
	media, err := s.bucket.UploadContentModel(ctx, req.GetRaw(), req.GetPreview(), s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content model",
			slog.String("err", err.Error()),
		)
		code := codes.Internal
		if errors.Is(err, bucket.ErrInvalidNonRaster) {
			code = codes.InvalidArgument
		}
		return nil, status.Errorf(code, "failed to upload model: %v", err)
	}
	// The model's own bytes, not the preview's: the row is the model.
	s.recordUploadMeta(ctx, media, fileName, int64(len(req.GetRaw())), sha256Hex(req.GetRaw()))
	return &pb_admin.UploadContentModelResponse{
		Media: media,
	}, nil
}

// DeleteFromBucket deletes a media item from the library — only when nothing uses it.
//
// IN USE MEANS KEPT. The owner's rule (MEDIA-MOBILE, 19.10): a file that something still shows is
// not deletable, full stop; only free files go. The foreign keys alone cannot enforce that: several
// columns into media(id) are ON DELETE SET NULL (tech card / fitting callouts, product swatch,
// material image, lab-dip swatch), and against those a plain DELETE does not fail — it succeeds and
// blanks somebody's picture. So the delete goes through DeleteMediaByIdIfUnused, which asks the
// usage registry and deletes under one row lock, and a held file is refused with FailedPrecondition
// naming who holds it ("media is in use: product Black Coat, tech card TC-01"). The FK mapping stays
// below as a backstop for a RESTRICT column the registry has not learned about yet.
//
// THE ROW GOES BEFORE ITS OBJECTS, and a refused row keeps them: S3 is only touched once the row is
// gone. A missing row counts as deleted (the store's contract), which keeps a repeated call harmless.
func (s *Server) DeleteFromBucket(ctx context.Context, req *pb_admin.DeleteFromBucketRequest) (*pb_admin.DeleteFromBucketResponse, error) {
	if req.GetId() <= 0 {
		return nil, status.Errorf(codes.InvalidArgument, "media id must be positive, got %d", req.GetId())
	}
	id := int(req.GetId())
	resp := &pb_admin.DeleteFromBucketResponse{}

	// Capture the media's object URLs before the row is gone so the backing S3
	// objects can be removed afterwards; deleting only the row leaves orphaned,
	// still-public CDN files (cost + data-leak). Best effort: a load failure only
	// means we can't clean S3, not that we should block the delete.
	media, mediaErr := s.repo.Media().GetMediaById(ctx, id)
	if mediaErr != nil {
		slog.Default().WarnContext(ctx, "can't load media before delete; S3 objects may be orphaned",
			slog.Int("id", id), slog.String("err", mediaErr.Error()))
	}

	deleted, refs, err := s.repo.Media().DeleteMediaByIdIfUnused(ctx, id)
	if err != nil {
		if s.repo.IsErrForeignKeyViolation(err) {
			slog.Default().ErrorContext(ctx, "media delete refused by a foreign key the usage registry does not list",
				slog.Int("id", id), slog.String("err", err.Error()))
			return nil, status.Error(codes.FailedPrecondition, mediaInUseUnlistedMessage)
		}
		slog.Default().ErrorContext(ctx, "can't delete object from bucket",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to delete media: %v", err)
	}
	if !deleted {
		slog.Default().InfoContext(ctx, "media delete refused: still in use",
			slog.Int("id", id), slog.Any("used_by", tcflUsageSummary(refs)))
		return nil, status.Error(codes.FailedPrecondition, mediaInUseMessage(refs))
	}

	// The row is gone; remove the S3 objects it referenced. Failures here only leak
	// bytes (already de-referenced), so log and continue rather than fail the RPC.
	if media != nil {
		if delErr := s.bucket.DeleteObjects(ctx, media.FullSizeMediaURL, media.CompressedMediaURL, media.ThumbnailMediaURL); delErr != nil {
			slog.Default().ErrorContext(ctx, "media row deleted but S3 objects may be orphaned",
				slog.Int("id", id), slog.String("err", delErr.Error()))
		}
	}

	err = s.repo.Hero().RefreshHero(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't refresh hero",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "media deleted but failed to refresh hero: %v", err)
	}
	return resp, nil
}

// mediaInUsePrefix opens every refusal of a held file, so the client can tell «kept because used»
// from any other FailedPrecondition by one stable string; the gRPC code is the primary signal.
const mediaInUsePrefix = "media is in use"

// mediaInUseUnlistedMessage is the backstop: the database refused, but the usage registry named no
// holder — a RESTRICT foreign key into media(id) that mediaRefRegistry has not been taught.
const mediaInUseUnlistedMessage = mediaInUsePrefix + ": referenced by a table the usage list does not cover"

// mediaInUseMaxPlaces bounds the places named in a refusal. A logo can sit on dozens of products;
// the message is a toast line, and the full list is one GetMediaUsage call away.
const mediaInUseMaxPlaces = 3

// mediaInUseMessage renders the holders of a refused delete as one short line:
// "media is in use: product Black Coat, tech card TC-01 +2 more".
//
// One place per (kind, entity): the registry reports a card once per slot it uses the file in, and
// «tech card TC-01, tech card TC-01» says nothing the first mention did not. Order is the
// registry's own (kind, entity, slot), so the message is stable for the same state.
func mediaInUseMessage(refs []entity.MediaUsageRef) string {
	type place struct {
		kind string
		id   int
	}
	seen := make(map[place]struct{}, len(refs))
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		p := place{kind: r.Kind, id: r.EntityId}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		names = append(names, mediaUsagePlaceName(r))
	}
	if len(names) == 0 {
		return mediaInUsePrefix
	}
	msg := mediaInUsePrefix + ": " + strings.Join(names[:min(len(names), mediaInUseMaxPlaces)], ", ")
	if extra := len(names) - mediaInUseMaxPlaces; extra > 0 {
		msg += fmt.Sprintf(" +%d more", extra)
	}
	return msg
}

// mediaUsagePlaceName is «<kind> <name>» for one holder — "product Black Coat", "tech card TC-01".
// The kind is spelled the way the admin client spells it (usageKindLabel: snake_case → spaces).
// The registry's fallback labels already carry the kind ("product 412", "tech card 88", a sample's
// "TC-01 sample 3"), so a label that names its kind as a word is not prefixed a second time.
func mediaUsagePlaceName(r entity.MediaUsageRef) string {
	kind := strings.ReplaceAll(strings.TrimSpace(r.Kind), "_", " ")
	if kind == "" {
		kind = "elsewhere"
	}
	label := strings.TrimSpace(r.Label)
	if label == "" {
		return fmt.Sprintf("%s %d", kind, r.EntityId)
	}
	if strings.Contains(" "+strings.ToLower(label)+" ", " "+kind+" ") {
		return label
	}
	return kind + " " + label
}

// ListObjects
func (s *Server) ListObjectsPaged(ctx context.Context, req *pb_admin.ListObjectsPagedRequest) (*pb_admin.ListObjectsPagedResponse, error) {
	of := dto.ConvertPBCommonOrderFactorToEntity(req.OrderFactor)
	limit, offset := clampPagination(int(req.Limit), int(req.Offset))
	list, err := s.repo.Media().ListMediaPaged(ctx, limit, offset, of)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list objects from bucket",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to list media: %v", err)
	}

	entities := make([]*pb_common.MediaFull, 0, len(list))
	for _, m := range list {
		entities = append(entities, dto.ConvertEntityToCommonMedia(&m))
	}

	return &pb_admin.ListObjectsPagedResponse{
		List: entities,
	}, nil
}

// ListMediaMonths returns the UTC calendar-month index for the media library.
func (s *Server) ListMediaMonths(ctx context.Context, _ *pb_admin.ListMediaMonthsRequest) (*pb_admin.ListMediaMonthsResponse, error) {
	list, err := s.repo.Media().ListMediaMonths(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list media months",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to list media months: %v", err)
	}

	months := make([]*pb_admin.MonthCount, 0, len(list))
	for _, m := range list {
		months = append(months, &pb_admin.MonthCount{
			Year:  int32(m.Year),
			Month: int32(m.Month),
			Count: int32(m.Count),
		})
	}

	return &pb_admin.ListMediaMonthsResponse{Months: months}, nil
}

// ListMediaFacets returns whole-library counts for the media filter rail, independent of paging.
func (s *Server) ListMediaFacets(ctx context.Context, _ *pb_admin.ListMediaFacetsRequest) (*pb_admin.ListMediaFacetsResponse, error) {
	list, total, err := s.repo.Media().ListMediaFacets(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list media facets",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to list media facets: %v", err)
	}

	rows := make([]*pb_admin.MediaFacetRow, 0, len(list))
	for _, row := range list {
		rows = append(rows, &pb_admin.MediaFacetRow{
			IsVideo: row.IsVideo,
			Width:   int32(row.Width),
			Height:  int32(row.Height),
			InUse:   row.InUse,
			Count:   int32(row.Count),
		})
	}

	return &pb_admin.ListMediaFacetsResponse{Rows: rows, Total: int32(total)}, nil
}

// GetMediaUsage reports where each requested media item is still referenced.
//
// Without it the library cannot distinguish a free file from one on the storefront, and
// DeleteFromBucket's FailedPrecondition is the operator's only (useless) feedback: the FK
// refuses, and nothing says which of the twenty-one referencing columns held the file.
//
// Every requested id is answered, including unreferenced and non-existent ones, which come
// back with an empty refs list. Omitting them would make "unused" indistinguishable from a
// response the client failed to match up.
//
// THE KIND DICTIONARY, as the registry emits it (internal/store/content/media_usage.go):
// product | archive | model | material | task | tech_card | fitting | sample | design_picture |
// design_edit_layer. The last two are the DESIGN band and both hold their media with ON DELETE
// RESTRICT, so they are the kinds an operator is most likely to meet on a refused delete — a
// picture of the band, and the base a saved edit layer was drawn over. A kind that reaches the
// client without being in this list is a registry entry somebody added without deciding what the
// operator should be shown.
func (s *Server) GetMediaUsage(ctx context.Context, req *pb_admin.GetMediaUsageRequest) (*pb_admin.GetMediaUsageResponse, error) {
	// Deduplicate before counting against the cap: a client repeating an id must not be able
	// to burn the budget, and the store would only fold the duplicates away anyway.
	seen := make(map[int]struct{}, len(req.GetMediaIds()))
	ids := make([]int, 0, len(req.GetMediaIds()))
	for _, id := range req.GetMediaIds() {
		if id <= 0 {
			return nil, status.Errorf(codes.InvalidArgument, "media id must be positive, got %d", id)
		}
		if _, dup := seen[int(id)]; dup {
			continue
		}
		seen[int(id)] = struct{}{}
		ids = append(ids, int(id))
	}
	if len(ids) > maxMediaUsageIds {
		return nil, status.Errorf(codes.InvalidArgument,
			"at most %d media ids per request, got %d", maxMediaUsageIds, len(ids))
	}
	if len(ids) == 0 {
		return &pb_admin.GetMediaUsageResponse{}, nil
	}

	usage, err := s.repo.Media().GetMediaUsage(ctx, ids)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't get media usage",
			slog.String("err", err.Error()),
		)
		return nil, status.Errorf(codes.Internal, "failed to get media usage: %v", err)
	}

	usages := make([]*pb_admin.MediaUsage, 0, len(ids))
	for _, id := range ids {
		refs := make([]*pb_admin.MediaUsageRef, 0, len(usage[id]))
		for _, r := range usage[id] {
			refs = append(refs, &pb_admin.MediaUsageRef{
				Kind:     r.Kind,
				EntityId: int32(r.EntityId),
				Label:    r.Label,
				Slot:     r.Slot,
			})
		}
		usages = append(usages, &pb_admin.MediaUsage{
			MediaId: int32(id),
			Refs:    refs,
		})
	}

	return &pb_admin.GetMediaUsageResponse{
		Usages: usages,
	}, nil
}

// maxUploadFileName bounds the file name an upload records for the library list (media.lib_file_name
// is VARCHAR(255)).
const maxUploadFileName = 255

// uploadFileName validates the optional original file name an upload carries (02-DESIGN §2.5):
// trimmed, at most 255 runes, no path separators. Empty is allowed: older clients send none.
func uploadFileName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxUploadFileName {
		return "", status.Errorf(codes.InvalidArgument, "file_name must be at most %d characters", maxUploadFileName)
	}
	if strings.ContainsAny(name, `/\`) {
		return "", status.Error(codes.InvalidArgument, "file_name must not contain a path")
	}
	return name, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// dataURLSizeAndSha is the decoded length and sha256 of a "data:…;base64,…" payload, streamed so the
// picture is not decoded into a second copy next to the one the bucket already made. (0, "") when the
// envelope does not parse — the bucket has accepted it by then, so that is not expected.
func dataURLSizeAndSha(rawB64Image string) (int64, string) {
	_, payload, ok := strings.Cut(rawB64Image, ";base64,")
	if !ok {
		return 0, ""
	}
	h := sha256.New()
	n, err := io.Copy(h, base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimSpace(payload))))
	if err != nil || n == 0 {
		return 0, ""
	}
	return n, hex.EncodeToString(h.Sum(nil))
}

// recordUploadMeta writes what the library list shows about an upload: original name, size, uploader,
// sha of the original bytes. It runs only after the upload succeeded and never fails it — a failure
// is logged. The store COALESCEs every column, so a dedup hit keeps the first uploader's values.
func (s *Server) recordUploadMeta(ctx context.Context, m *pb_common.MediaFull, fileName string, size int64, sha string) {
	if s.repo == nil || m == nil || m.GetId() <= 0 {
		return
	}
	meta := entity.MediaLibraryMeta{
		FileName:     sql.NullString{String: fileName, Valid: fileName != ""},
		SizeBytes:    sql.NullInt64{Int64: size, Valid: size > 0},
		SourceSha256: sql.NullString{String: sha, Valid: sha != ""},
	}
	if uid := s.callerAdminID(ctx); uid > 0 {
		meta.UploadedById = sql.NullInt64{Int64: int64(uid), Valid: true}
	}
	if err := s.repo.Media().SetMediaLibraryMeta(ctx, int(m.GetId()), meta); err != nil {
		slog.Default().WarnContext(ctx, "can't record library meta of an upload",
			slog.Int("media_id", int(m.GetId())), slog.String("err", err.Error()))
	}
}
