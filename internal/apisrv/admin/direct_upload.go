package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/feature"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	"github.com/jekabolt/grbpwr-manager/internal/techcardarchive"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ─────────────────────────────────────────────────────────────────────────────
// DIRECT UPLOAD: presign → the browser PUTs to the bucket → complete.
//
// Safari answers 408 on a big multipart POST through the platform. These four routes take the body
// off the server: POST /api/uploads/presign hands out a presigned PUT and a signed token, the browser
// PUTs the bytes straight into the bucket, and one small JSON "complete" call per kind does what the
// multipart handler does after its stream — same checks, same rows, same response bytes. The
// multipart routes stay as they are: they are the fallback.
//
// THE TOKEN IS THE ONLY SOURCE OF THE OBJECT KEY. A complete call never names a key; it names a token
// the server signed for one kind, one key, one team and one user (direct_upload_token.go). Declared
// size and content type ride in it too, so the size check at completion compares against what the
// presign admitted, not against what the completion claims.
//
// Every route sits behind the same WithAdminAuthz + fair wrapper as the multipart uploads (app
// wiring) and repeats the multipart handler's own section check, failing closed.
// ─────────────────────────────────────────────────────────────────────────────

const (
	// maxDirectLibraryBytes is the files-library multipart route's own ceiling
	// (httpapi.maxFileUploadBodyBytes): the same file is refused the same way by either door.
	maxDirectLibraryBytes = 95 << 20
	// maxDirectJSONBytes bounds a presign / complete body: a token, a name, topics and at most one
	// 2 MiB preview in base64. The route's limitBody is the outer bound.
	maxDirectJSONBytes = 4 << 20
	// directArchiveContentType is what an archive PUT must carry, whatever the browser thinks a .zip is.
	directArchiveContentType = "application/zip"
)

// SetDirectUploadPepper turns the direct-upload routes on: the token key is derived from pepper
// (the pattern-token pepper, required at boot). Call before serving.
func (s *Server) SetDirectUploadPepper(pepper string) error {
	signer, err := newDirectUploadSigner(pepper)
	if err != nil {
		return err
	}
	s.directUploads = signer
	return nil
}

// SetResponseURLSigner hangs the gateway's private-file url signing on the responses built here
// (teams mode). nil leaves them as built.
func (s *Server) SetResponseURLSigner(f func(ctx context.Context, m proto.Message) proto.Message) {
	s.responseURLs = f
}

type presignRequest struct {
	Kind        string `json:"kind"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

type presignResponse struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt string            `json:"expires_at"`
	Token     string            `json:"token"`
}

type fileUploadCompleteRequest struct {
	Token      string   `json:"token"`
	FileName   string   `json:"file_name"`
	TopicIds   []int32  `json:"topic_ids"`
	NewTopics  []string `json:"new_topics"`
	PreviewB64 string   `json:"preview_b64"`
}

type contentImageCompleteRequest struct {
	Token            string `json:"token"`
	FileName         string `json:"file_name"`
	PreserveOriginal bool   `json:"preserve_original"`
}

type techCardArchiveCompleteRequest struct {
	Token string `json:"token"`
}

// directKind is what differs between the three kinds at presign time.
type directKind struct {
	feature   feature.Key
	maxBytes  int64
	forbidden string
	allowed   func(authsrv.AdminAuthz) bool
}

func sectionWriter(section string) func(authsrv.AdminAuthz) bool {
	return func(a authsrv.AdminAuthz) bool {
		return a.FullAccess() || a.Perms[section].Covers(entity.AccessWrite)
	}
}

// rpcAllowed is the interceptor's own decision for an admin RPC, for a route that stands in for it.
func rpcAllowed(name string) func(authsrv.AdminAuthz) bool {
	return func(a authsrv.AdminAuthz) bool {
		full := rbac.MethodPrefix + name
		if a.Legacy {
			return rbac.AllowPreRBAC(full)
		}
		return rbac.Allow(full, a.Super, a.Perms)
	}
}

// directKindFor is the policy of one direct-upload kind (a func, not a package map: tools/tenantgate
// keeps package-level state out of the server).
func directKindFor(kind string) (directKind, bool) {
	switch kind {
	case bucket.DirectUploadLibrary:
		return directKind{
			feature:   feature.Files,
			maxBytes:  maxDirectLibraryBytes,
			forbidden: "files:write is required to upload",
			allowed:   sectionWriter(rbac.SectionFiles),
		}, true
	case bucket.DirectUploadContent:
		return directKind{
			feature:   feature.Media,
			maxBytes:  bucket.MaxVerbatimImageBytes,
			forbidden: "content:write is required to upload an image",
			allowed:   rpcAllowed("UploadContentImage"),
		}, true
	case bucket.DirectUploadArchive:
		return directKind{
			feature:   feature.TechCards,
			maxBytes:  techcardarchive.MaxUploadedArchiveBytes,
			forbidden: "tech_cards:write is required to import a tech card archive",
			allowed:   sectionWriter(rbac.SectionTechCards),
		}, true
	default:
		return directKind{}, false
	}
}

// checkDirectKind is the section check (fail closed) plus the kind's feature: the presign route is
// shared by three features, so the chain maps it to Core and the kind's own switch is asked here.
// It answers false after writing the refusal.
func checkDirectKind(ctx context.Context, w http.ResponseWriter, k directKind) bool {
	authz, ok := authsrv.GetAdminAuthz(ctx)
	if !ok || !k.allowed(authz) {
		writeUploadError(w, http.StatusForbidden, k.forbidden)
		return false
	}
	if ws, ok := authsrv.GetWorkspace(ctx); ok && !slices.Contains(ws.Features, k.feature) {
		writeUploadError(w, http.StatusForbidden, "feature_off")
		return false
	}
	return true
}

// decodeDirectJSON reads one strict JSON body: an unknown field is a 400, as on the gateway.
func decodeDirectJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxDirectJSONBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeUploadError(w, http.StatusRequestEntityTooLarge, "the request body is too large")
			return false
		}
		writeUploadError(w, http.StatusBadRequest, "the request body is not valid JSON: "+err.Error())
		return false
	}
	return true
}

// directContentType is the declared type reduced to a bare media type that can be signed and stored
// (library_file.content_type is VARCHAR(128)); anything unparseable is octet-stream.
func directContentType(declared string) string {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(declared))
	if err != nil || mt == "" || len(mt) > maxContentTypeLen {
		return "application/octet-stream"
	}
	return mt
}

// verifyDirectToken checks the token and binds it to the caller and the kind. It answers false after
// writing the refusal.
func (s *Server) verifyDirectToken(ctx context.Context, w http.ResponseWriter, token, kind string) (directUploadClaims, bool) {
	if s.directUploads == nil {
		writeUploadError(w, http.StatusServiceUnavailable, "direct upload is not configured")
		return directUploadClaims{}, false
	}
	c, err := s.directUploads.verify(token)
	if err == nil {
		err = c.bindCaller(ctx, kind)
	}
	switch {
	case err == nil:
		return c, true
	case errors.Is(err, errUploadTokenCaller):
		writeUploadError(w, http.StatusForbidden, err.Error())
	default:
		writeUploadError(w, http.StatusBadRequest, err.Error())
	}
	return directUploadClaims{}, false
}

// statDirect is the HEAD of a completion: the object must be there, non-empty and no larger than
// what was declared (and than the kind's ceiling). A bad object is discarded — it was never
// admitted, so nothing is taken off the meter. It answers false after writing the refusal.
func (s *Server) statDirect(ctx context.Context, w http.ResponseWriter, c directUploadClaims, maxBytes int64) (int64, bool) {
	size, err := s.bucket.StatDirectUpload(ctx, c.Key)
	if err != nil {
		if errors.Is(err, bucket.ErrDirectUploadMissing) {
			writeUploadError(w, http.StatusConflict, "the file has not been uploaded")
			return 0, false
		}
		slog.Default().ErrorContext(ctx, "direct upload: can't stat the object",
			slog.String("object_key", c.Key), slog.String("err", err.Error()))
		writeUploadError(w, http.StatusInternalServerError, "could not check the upload")
		return 0, false
	}
	if size <= 0 {
		s.discardDirect(ctx, c.Key)
		writeUploadError(w, http.StatusBadRequest, "the file is empty")
		return 0, false
	}
	if size > c.Size || size > maxBytes {
		s.discardDirect(ctx, c.Key)
		writeUploadError(w, http.StatusRequestEntityTooLarge, "the uploaded file is larger than declared")
		return 0, false
	}
	return size, true
}

func (s *Server) discardDirect(ctx context.Context, key string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.bucket.DiscardDirectUpload(cctx, key); err != nil {
		slog.Default().ErrorContext(cctx, "direct upload: orphaned object",
			slog.String("object_key", key), slog.String("err", err.Error()))
	}
}

// admitDirect counts the object to the team's storage. A full team gets the object discarded and 507.
func (s *Server) admitDirect(ctx context.Context, w http.ResponseWriter, key string, size int64) bool {
	if err := s.bucket.AdmitDirectUpload(ctx, size); err != nil {
		s.discardDirect(ctx, key)
		if bucket.IsStorageFull(err) {
			writeUploadError(w, http.StatusInsufficientStorage, "storage full")
			return false
		}
		slog.Default().ErrorContext(ctx, "direct upload: can't admit the object",
			slog.String("object_key", key), slog.String("err", err.Error()))
		writeUploadError(w, http.StatusInternalServerError, "could not store the file")
		return false
	}
	return true
}

// DirectUploadPresignHandler is POST /api/uploads/presign.
func (s *Server) DirectUploadPresignHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		defer r.Body.Close()
		if s.directUploads == nil {
			writeUploadError(w, http.StatusServiceUnavailable, "direct upload is not configured")
			return
		}
		var req presignRequest
		if !decodeDirectJSON(w, r, &req) {
			return
		}
		k, ok := directKindFor(req.Kind)
		if !ok {
			writeUploadError(w, http.StatusBadRequest, `kind must be one of "library", "content", "archive"`)
			return
		}
		if !checkDirectKind(ctx, w, k) {
			return
		}

		contentType := directContentType(req.ContentType)
		var importID string
		switch req.Kind {
		case bucket.DirectUploadLibrary:
			if _, err := dto.ValidateLibraryFileName(req.FileName); err != nil {
				writeUploadError(w, http.StatusBadRequest, err.Error())
				return
			}
		case bucket.DirectUploadContent:
			if _, err := uploadFileName(req.FileName); err != nil {
				writeUploadError(w, http.StatusBadRequest, status.Convert(err).Message())
				return
			}
		case bucket.DirectUploadArchive:
			contentType = directArchiveContentType
			id, err := tcupMintImportID()
			if err != nil {
				slog.Default().ErrorContext(ctx, "direct upload: can't mint an import id", slog.String("err", err.Error()))
				writeUploadError(w, http.StatusInternalServerError, "could not prepare the upload")
				return
			}
			importID = id
		}
		if req.Size <= 0 {
			writeUploadError(w, http.StatusBadRequest, "size must be a positive number of bytes")
			return
		}
		if req.Size > k.maxBytes {
			writeUploadError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("the file is larger than the %d MiB this server accepts", k.maxBytes>>20))
			return
		}
		if err := s.bucket.StorageRoomFor(ctx, req.Size); err != nil {
			writeUploadError(w, http.StatusInsufficientStorage, "storage full")
			return
		}

		ext := strings.TrimPrefix(filepath.Ext(strings.TrimSpace(req.FileName)), ".")
		key, putURL, expiresAt, err := s.bucket.PresignDirectUpload(ctx, req.Kind, ext, contentType, importID)
		if err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't presign",
				slog.String("kind", req.Kind), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not prepare the upload")
			return
		}
		team, user, userID := directUploadCaller(ctx)
		token, err := s.directUploads.sign(directUploadClaims{
			Kind: req.Kind, Key: key, Team: team, User: user, UserID: userID,
			Size: req.Size, ContentType: contentType, ImportID: importID,
		})
		if err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't sign the token", slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not prepare the upload")
			return
		}

		slog.Default().InfoContext(ctx, "direct upload presigned",
			slog.String("username", user), slog.String("kind", req.Kind),
			slog.String("object_key", key), slog.Int64("declared_bytes", req.Size))
		writeDirectJSON(ctx, w, presignResponse{
			URL:       putURL,
			Method:    http.MethodPut,
			Headers:   map[string]string{"Content-Type": contentType},
			ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
			Token:     token,
		})
	})
}

// FileUploadCompleteHandler is POST /api/files/upload-complete: what FileUploadHandler does after its
// stream, for an object the browser PUT itself. Same validation, same row, same response bytes.
//
// IDEMPOTENT. The object key is UNIQUE in library_file, so a second completion of one token finds the
// row the first one made and answers it — never a second row, never a second count on the meter,
// and never a delete of bytes a row points at.
func (s *Server) FileUploadCompleteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		started := time.Now()
		defer r.Body.Close()
		k, _ := directKindFor(bucket.DirectUploadLibrary)
		authz, ok := authsrv.GetAdminAuthz(ctx)
		if !ok || !k.allowed(authz) {
			writeUploadError(w, http.StatusForbidden, k.forbidden)
			return
		}
		username := authsrv.GetAdminUsername(ctx)
		var req fileUploadCompleteRequest
		if !decodeDirectJSON(w, r, &req) {
			return
		}
		c, ok := s.verifyDirectToken(ctx, w, req.Token, bucket.DirectUploadLibrary)
		if !ok {
			return
		}
		fileName, err := dto.ValidateLibraryFileName(req.FileName)
		if err != nil {
			writeUploadError(w, http.StatusBadRequest, err.Error())
			return
		}
		topicIDs, newTopics, err := dto.ConvertPbTopicSelectionToEntity(req.TopicIds, req.NewTopics)
		if err != nil {
			writeUploadError(w, http.StatusBadRequest, err.Error())
			return
		}
		preview, err := decodePreviewB64(req.PreviewB64)
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errPreviewTooLarge) {
				code = http.StatusRequestEntityTooLarge
			}
			writeUploadError(w, code, err.Error())
			return
		}

		// A repeated completion: the row exists, answer it.
		if id, err := s.repo.Files().GetFileIdByObjectKey(ctx, c.Key); err == nil {
			s.writeStoredLibraryFile(ctx, w, id)
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			slog.Default().ErrorContext(ctx, "direct upload: can't look up the object's row",
				slog.String("object_key", c.Key), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not record the file")
			return
		}

		if _, ok := s.statDirect(ctx, w, c, k.maxBytes); !ok {
			return
		}
		sha256hex, size, err := s.hashDirect(ctx, c.Key, c.Size)
		if err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't read the object back",
				slog.String("object_key", c.Key), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not read the uploaded file")
			return
		}
		if size == 0 {
			s.discardDirect(ctx, c.Key)
			writeUploadError(w, http.StatusBadRequest, "the file is empty")
			return
		}
		if size > c.Size {
			s.discardDirect(ctx, c.Key)
			writeUploadError(w, http.StatusRequestEntityTooLarge, "the uploaded file is larger than declared")
			return
		}
		if !s.admitDirect(ctx, w, c.Key, size) {
			return
		}

		// From here the object is counted: every failure removes it through the metered path.
		previewKey := ""
		if len(preview) > 0 {
			previewKey, err = s.bucket.UploadLibraryPreview(ctx, preview, "")
			if err != nil {
				if errors.Is(err, bucket.ErrInvalidLibraryUpload) {
					cleanupObjects(ctx, s.bucket, c.Key)
					writeUploadError(w, http.StatusBadRequest, "the preview image must be a PNG or WebP")
					return
				}
				slog.Default().ErrorContext(ctx, "library preview failed, storing without one",
					slog.String("username", username), slog.String("err", err.Error()))
				previewKey = ""
			}
		}

		insert := &entity.LibraryFileInsert{
			ObjectKey:        c.Key,
			PreviewObjectKey: nullStringOrEmpty(previewKey),
			FileName:         fileName,
			ContentType:      c.ContentType,
			SizeBytes:        size,
			Sha256:           sha256hex,
			UploadedBy:       username,
		}
		id, err := s.repo.Files().AddFile(ctx, insert, topicIDs, newTopics)
		if err != nil {
			// A concurrent completion of the same token won the UNIQUE object key: the object is
			// that row's now. Give the admission back, drop only our preview, answer its row.
			if s.repo.IsErrUniqueViolation(err) {
				if wid, lerr := s.repo.Files().GetFileIdByObjectKey(ctx, c.Key); lerr == nil {
					s.bucket.ReleaseDirectUpload(ctx, size)
					if previewKey != "" {
						cleanupObjects(ctx, s.bucket, previewKey)
					}
					s.writeStoredLibraryFile(ctx, w, wid)
					return
				}
			}
			cleanupObjects(ctx, s.bucket, c.Key, previewKey)
			if s.repo.IsErrForeignKeyViolation(err) {
				writeUploadError(w, http.StatusBadRequest, "topic_id does not reference an existing topic")
				return
			}
			slog.Default().ErrorContext(ctx, "can't record library file",
				slog.String("username", username), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not record the file")
			return
		}

		slog.Default().InfoContext(ctx, "library file uploaded directly",
			slog.String("username", username),
			slog.Int("id", id),
			slog.String("file_name", fileName),
			slog.String("content_type", c.ContentType),
			slog.Int64("size_bytes", size),
			slog.String("sha256", sha256hex),
			slog.Bool("has_preview", previewKey != ""),
			slog.Duration("took", time.Since(started)))
		s.writeStoredLibraryFile(ctx, w, id)
	})
}

// writeStoredLibraryFile answers a completed library upload exactly as FileUploadHandler does.
func (s *Server) writeStoredLibraryFile(ctx context.Context, w http.ResponseWriter, id int) {
	stored, err := s.repo.Files().GetFileById(ctx, id)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read back library file", slog.String("err", err.Error()))
		writeUploadError(w, http.StatusInternalServerError, "the file was stored but could not be read back")
		return
	}
	pb := s.withLibraryURLs(ctx, stored, dto.ConvertEntityLibraryFileToPb(stored))
	writeUploadSuccess(w, pb, s.duplicatesFor(ctx, stored.Sha256, id))
}

// hashDirect streams the object once: its sha256 and its real length, read up to declared+1 bytes so
// an object that grew after the HEAD is still caught as too large.
func (s *Server) hashDirect(ctx context.Context, key string, declared int64) (string, int64, error) {
	rc, err := s.bucket.OpenDirectUpload(ctx, key)
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(rc, declared+1))
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

var errPreviewTooLarge = errors.New("the preview image is too large")

// decodePreviewB64 accepts a bare base64 string or a data URL; empty = no preview.
func decodePreviewB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if _, payload, ok := strings.Cut(s, ";base64,"); ok && strings.HasPrefix(s, "data:") {
		s = payload
	}
	if base64.StdEncoding.DecodedLen(len(s)) > maxUploadPreviewBytes+3 {
		return nil, errPreviewTooLarge
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("preview_b64 is not valid base64")
	}
	if len(raw) > maxUploadPreviewBytes {
		return nil, errPreviewTooLarge
	}
	return raw, nil
}

// ContentImageCompleteHandler is POST /api/content/image-complete: UploadContentImage for an image
// the browser PUT into the staging folder. The staged object is read, run through the RPC's own
// pipeline (re-encode, or verbatim with preserve_original), and deleted; the answer is the RPC's
// response in the gateway's bytes (protojson, camelCase, unpopulated fields emitted).
func (s *Server) ContentImageCompleteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		defer r.Body.Close()
		k, _ := directKindFor(bucket.DirectUploadContent)
		authz, ok := authsrv.GetAdminAuthz(ctx)
		if !ok || !k.allowed(authz) {
			writeUploadError(w, http.StatusForbidden, k.forbidden)
			return
		}
		var req contentImageCompleteRequest
		if !decodeDirectJSON(w, r, &req) {
			return
		}
		c, ok := s.verifyDirectToken(ctx, w, req.Token, bucket.DirectUploadContent)
		if !ok {
			return
		}
		fileName, err := uploadFileName(req.FileName)
		if err != nil {
			writeUploadError(w, http.StatusBadRequest, status.Convert(err).Message())
			return
		}
		size, ok := s.statDirect(ctx, w, c, k.maxBytes)
		if !ok {
			return
		}
		raw, err := s.readDirect(ctx, c.Key, size)
		if err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't read the staged image",
				slog.String("object_key", c.Key), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not read the uploaded file")
			return
		}
		// The staging object has done its job whatever happens next: the media is made from raw.
		s.discardDirect(ctx, c.Key)
		if int64(len(raw)) > c.Size || int64(len(raw)) > k.maxBytes {
			writeUploadError(w, http.StatusRequestEntityTooLarge, "the uploaded file is larger than declared")
			return
		}

		var resp *pb_admin.UploadContentImageResponse
		if req.PreserveOriginal {
			resp, err = s.uploadContentImageVerbatimRaw(ctx, raw, c.ContentType, fileName)
		} else {
			resp, err = s.uploadContentImageBytes(ctx, raw, c.ContentType, fileName)
		}
		if err != nil {
			if bucket.IsStorageFull(err) {
				writeUploadError(w, http.StatusInsufficientStorage, "storage full")
				return
			}
			st := status.Convert(err)
			writeUploadError(w, runtime.HTTPStatusFromCode(st.Code()), st.Message())
			return
		}
		var out proto.Message = resp
		if s.responseURLs != nil {
			out = s.responseURLs(ctx, resp)
		}
		body, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(out)
		if err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't marshal the media response", slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not encode the response")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(body); err != nil {
			slog.Default().ErrorContext(ctx, "direct upload: can't write the media response", slog.String("err", err.Error()))
		}
	})
}

// uploadContentImageBytes is the re-encoding branch of UploadContentImage for raw bytes.
func (s *Server) uploadContentImageBytes(ctx context.Context, raw []byte, declared, fileName string) (*pb_admin.UploadContentImageResponse, error) {
	m, err := s.bucket.UploadContentImageBytes(ctx, raw, declared, s.bucket.GetBaseFolder(), bucket.GetMediaName())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't upload content image", slog.String("err", err.Error()))
		if bucket.IsStorageFull(err) {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "failed to upload image: %v", err)
	}
	s.recordUploadMeta(ctx, m, fileName, int64(len(raw)), sha256Hex(raw))
	return &pb_admin.UploadContentImageResponse{Media: m}, nil
}

// readDirect reads a staged object whole (an image is bounded by the kind's ceiling), up to size+1
// bytes so growth after the HEAD shows.
func (s *Server) readDirect(ctx context.Context, key string, size int64) ([]byte, error) {
	rc, err := s.bucket.OpenDirectUpload(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, size+1))
}

// TechCardArchiveUploadCompleteHandler is POST /api/techcard-archive/upload-complete: what
// TechCardArchiveUploadHandler does after its stream — dry run, import row, the same response.
//
// IDEMPOTENT. The import id is minted at presign and sealed into the token, so a repeated completion
// finds its import row and answers it (dry run re-read, nothing written, nothing counted).
func (s *Server) TechCardArchiveUploadCompleteHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		started := time.Now()
		defer r.Body.Close()
		k, _ := directKindFor(bucket.DirectUploadArchive)
		authz, ok := authsrv.GetAdminAuthz(ctx)
		if !ok || !k.allowed(authz) {
			writeUploadError(w, http.StatusForbidden, k.forbidden)
			return
		}
		username := authsrv.GetAdminUsername(ctx)
		var req techCardArchiveCompleteRequest
		if !decodeDirectJSON(w, r, &req) {
			return
		}
		c, ok := s.verifyDirectToken(ctx, w, req.Token, bucket.DirectUploadArchive)
		if !ok {
			return
		}
		if c.ImportID == "" {
			writeUploadError(w, http.StatusBadRequest, errUploadTokenInvalid.Error())
			return
		}
		importID := c.ImportID

		existing, err := s.repo.TechCards().GetTechCardImportByImportID(ctx, importID)
		switch {
		case err == nil:
			if existing.ObjectKey != c.Key {
				writeUploadError(w, http.StatusConflict, "this import belongs to another upload")
				return
			}
			report, _, _, ok := s.tcupDryRun(ctx, w, importID, existing.ObjectKey)
			if !ok {
				return
			}
			tcupWriteUploadResponse(ctx, w, importID, report)
			return
		case !errors.Is(err, sql.ErrNoRows):
			slog.Default().ErrorContext(ctx, "direct upload: can't look up the import",
				slog.String("import_id", importID), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "could not record the archive")
			return
		}

		size, ok := s.statDirect(ctx, w, c, k.maxBytes)
		if !ok {
			return
		}
		if !s.admitDirect(ctx, w, c.Key, size) {
			return
		}
		report, manifestRaw, colorwaysRaw, ok := s.tcupDryRun(ctx, w, importID, c.Key)
		if !ok {
			cleanupObjects(ctx, s.bucket, c.Key)
			return
		}
		if err := s.repo.TechCards().CreateTechCardImportRow(ctx, importID, c.Key,
			manifestRaw, colorwaysRaw, username); err != nil {
			// A concurrent completion of the same token made the row first: it owns the object.
			if row, lerr := s.repo.TechCards().GetTechCardImportByImportID(ctx, importID); lerr == nil && row.ObjectKey == c.Key {
				s.bucket.ReleaseDirectUpload(ctx, size)
				tcupWriteUploadResponse(ctx, w, importID, report)
				return
			}
			cleanupObjects(ctx, s.bucket, c.Key)
			slog.Default().ErrorContext(ctx, "tech card import: can't record the import row",
				slog.String("username", username), slog.String("import_id", importID),
				slog.String("object_key", c.Key), slog.String("err", err.Error()))
			writeUploadError(w, http.StatusInternalServerError, "the archive was read but could not be recorded")
			return
		}

		slog.Default().InfoContext(ctx, "tech card archive uploaded directly for import",
			slog.String("username", username),
			slog.String("import_id", importID),
			slog.String("object_key", c.Key),
			slog.String("style_number", report.GetStyleNumber()),
			slog.Int("report_lines", len(report.GetLines())),
			slog.Duration("took", time.Since(started)))
		tcupWriteUploadResponse(ctx, w, importID, report)
	})
}

// tcupWriteUploadResponse writes the archive upload's answer: the same tcupUploadResponse bytes the
// multipart route writes.
func tcupWriteUploadResponse(ctx context.Context, w http.ResponseWriter, importID string, report *pb_admin.TechCardImportReport) {
	reportJSON, err := protojson.MarshalOptions{EmitUnpopulated: true, UseProtoNames: false}.Marshal(report)
	if err != nil {
		slog.Default().ErrorContext(ctx, "tech card import: can't marshal the dry-run report",
			slog.String("import_id", importID), slog.String("err", err.Error()))
		writeUploadError(w, http.StatusInternalServerError, "could not encode the report")
		return
	}
	writeDirectJSON(ctx, w, tcupUploadResponse{ImportID: importID, DryRun: true, Report: reportJSON})
}

func writeDirectJSON(ctx context.Context, w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Default().ErrorContext(ctx, "direct upload: can't write the response", slog.String("err", err.Error()))
	}
}
