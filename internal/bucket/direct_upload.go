package bucket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// DIRECT UPLOAD. Safari answers 408 on a big multipart POST through the platform, so the browser
// PUTs the bytes straight into the bucket with a presigned url and then asks the server to
// "complete": the server never relays the body. Each kind lands where its multipart twin puts it:
//
//   - library: {base}/[t/{fk}/]files-library/… — the key UploadLibraryObject would mint;
//   - archive: [{base}/t/{fk}/]techcard-imports/<importID>.zip — UploadImportObject's key;
//   - content: {base}/[t/{fk}/]uploads-staging/… — a scratch object the complete call reads, turns
//     into media variants through the ordinary pipeline, and deletes.
//
// THE STORAGE METER. The PUT goes around put() (presignPut, meter.go), so the cap is applied when the upload is completed:
// AdmitDirectUpload reserves the object's real size exactly as a known-size put would, and a refused
// admission leaves the caller to DiscardDirectUpload the object (unmetered: it was never counted).
// An object whose completion never comes is an orphan nobody counts (known gap; the daily recount
// sees it).

const (
	DirectUploadLibrary = "library"
	DirectUploadContent = "content"
	DirectUploadArchive = "archive"

	// directUploadStagingFolder holds the content kind's scratch objects until completion.
	directUploadStagingFolder = "uploads-staging"
	// DirectUploadPutTTL is how long a presigned PUT stays usable.
	DirectUploadPutTTL = 15 * time.Minute
)

var (
	// ErrDirectUploadMissing: the presigned object was never PUT (or is gone already).
	ErrDirectUploadMissing = errors.New("bucket: the uploaded object is not there")
	// ErrDirectUploadKey: the key is not one a presign of this package mints.
	ErrDirectUploadKey = errors.New("bucket: not a direct-upload key")
	// ErrDirectUploadKind: an unknown kind.
	ErrDirectUploadKind = errors.New("bucket: unknown direct-upload kind")
)

// directUploadKey mints the object key for one presign.
func (b *Bucket) directUploadKey(ctx context.Context, kind, ext, importID string) (string, error) {
	switch kind {
	case DirectUploadLibrary, DirectUploadContent:
		name, err := libraryObjectName()
		if err != nil {
			return "", err
		}
		folder := libraryFolder
		if kind == DirectUploadContent {
			folder = directUploadStagingFolder
		}
		return b.constructFullPath(ctx, folder, name, sanitizeExt(ext))
	case DirectUploadArchive:
		if !isValidImportID(importID) {
			return "", fmt.Errorf("%w: import id %q is not a key-safe identifier", ErrInvalidArchiveUpload, importID)
		}
		root, err := b.Config.teamObjectRoot(ctx)
		if err != nil {
			return "", err
		}
		return root + ImportSegment + "/" + importID + archiveNameExt, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrDirectUploadKind, kind)
	}
}

// PresignDirectUpload mints the object key of a kind and a presigned PUT for it, valid for
// DirectUploadPutTTL. Content-Type is a SIGNED header: the browser must send exactly contentType,
// which the caller hands back to it. No acl header is signed — every direct-upload object is private.
// importID is used by the archive kind only.
func (b *Bucket) PresignDirectUpload(ctx context.Context, kind, ext, contentType, importID string) (string, string, time.Time, error) {
	key, err := b.directUploadKey(ctx, kind, ext, importID)
	if err != nil {
		return "", "", time.Time{}, err
	}
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	expiresAt := time.Now().UTC().Add(DirectUploadPutTTL)
	u, err := b.presignPut(ctx, key, ct, DirectUploadPutTTL)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("presign direct upload %q: %w", key, err)
	}
	return key, u, expiresAt, nil
}

// directUploadKeyOK guards every read/stat/delete of this file: the key must sit under one of the
// three direct-upload folders and, in teams mode, belong to the ctx team.
func (b *Bucket) directUploadKeyOK(ctx context.Context, objectKey string) (string, error) {
	key := strings.Trim(strings.TrimSpace(objectKey), "/")
	if !isManagedKeyInSegment(key, libraryFolder) &&
		!isManagedKeyInSegment(key, directUploadStagingFolder) &&
		!isManagedKeyInSegment(key, ImportSegment) {
		return "", fmt.Errorf("%w: %q", ErrDirectUploadKey, objectKey)
	}
	if err := b.refuseForeignKey(ctx, key); err != nil {
		return "", err
	}
	return key, nil
}

// StatDirectUpload is the stored size of a presigned object; ErrDirectUploadMissing when the PUT never
// happened.
func (b *Bucket) StatDirectUpload(ctx context.Context, objectKey string) (int64, error) {
	key, err := b.directUploadKeyOK(ctx, objectKey)
	if err != nil {
		return 0, err
	}
	st, err := b.Client.StatObject(ctx, b.S3BucketName, key, minio.StatObjectOptions{})
	if err != nil {
		if resp := minio.ToErrorResponse(err); resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey" {
			return 0, fmt.Errorf("%w: %q", ErrDirectUploadMissing, key)
		}
		return 0, fmt.Errorf("stat direct upload %q: %w", key, err)
	}
	return st.Size, nil
}

// OpenDirectUpload streams a presigned object back (the complete call hashes or decodes it).
func (b *Bucket) OpenDirectUpload(ctx context.Context, objectKey string) (io.ReadCloser, error) {
	key, err := b.directUploadKeyOK(ctx, objectKey)
	if err != nil {
		return nil, err
	}
	obj, err := b.Client.GetObject(ctx, b.S3BucketName, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("open direct upload %q: %w", key, err)
	}
	return obj, nil
}

// DiscardDirectUpload removes a presigned object that was never admitted to the meter (refused,
// empty, oversize, or a content staging object after its media was made). An admitted object is
// removed through RemoveObjectsByKeys instead, which takes its size off the count.
func (b *Bucket) DiscardDirectUpload(ctx context.Context, objectKey string) error {
	key, err := b.directUploadKeyOK(ctx, objectKey)
	if err != nil {
		return err
	}
	if err := b.removeUnadmitted(ctx, key); err != nil {
		return fmt.Errorf("discard direct upload %q: %w", key, err)
	}
	return nil
}

// AdmitDirectUpload counts n bytes that are already in the bucket to the ctx team, exactly as put
// counts a known-size write: ErrStorageFull refuses (nothing is counted, the caller discards the
// object); any other meter error lets the upload pass and still counts the bytes.
func (b *Bucket) AdmitDirectUpload(ctx context.Context, n int64) error {
	m, team := b.meterTeam(ctx)
	if m == nil || n <= 0 {
		return nil
	}
	if err := m.Reserve(ctx, team, n, false); err != nil {
		if errors.Is(err, ErrStorageFull) {
			slog.Default().InfoContext(ctx, "storage cap: direct upload refused",
				slog.Int64("team", team), slog.Int64("bytes", n))
			return err
		}
		slog.Default().ErrorContext(ctx, "storage meter: reserve failed, direct upload passes",
			slog.Int64("team", team), slog.String("err", err.Error()))
		meterAdd(ctx, m, team, n)
	}
	return nil
}

// ReleaseDirectUpload gives back an admission whose object turned out to be owned already (a
// concurrent completion of the same upload won the row).
func (b *Bucket) ReleaseDirectUpload(ctx context.Context, n int64) {
	m, team := b.meterTeam(ctx)
	if m == nil || n <= 0 {
		return
	}
	meterAdd(ctx, m, team, -n)
}

// StorageRoomFor answers ErrStorageFull when n more bytes would not fit under the ctx team's cap.
// A probe: the reservation is given back at once. A meter error answers nil (accounting never stops
// work), and so does a ctx the meter does not count.
func (b *Bucket) StorageRoomFor(ctx context.Context, n int64) error {
	m, team := b.meterTeam(ctx)
	if m == nil {
		return nil
	}
	if n < 0 {
		n = 0
	}
	if err := m.Reserve(ctx, team, n, n == 0); err != nil {
		if errors.Is(err, ErrStorageFull) {
			return err
		}
		slog.Default().ErrorContext(ctx, "storage meter: room check failed, work passes",
			slog.Int64("team", team), slog.String("err", err.Error()))
		return nil
	}
	meterAdd(ctx, m, team, -n)
	return nil
}
