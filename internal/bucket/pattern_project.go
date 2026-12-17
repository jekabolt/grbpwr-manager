package bucket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/minio/minio-go/v7"
)

const PatternProjectSegment = "pattern-projects"

var (
	ErrInvalidPatternProjectObject  = errors.New("bucket: invalid pattern project object")
	ErrPatternProjectObjectTooLarge = errors.New("bucket: pattern project object exceeds the accepted size")
)

func validPatternProjectID(id string) bool {
	if len(id) != 26 {
		return false
	}
	for _, r := range id {
		if (r < 'A' || r > 'Z') && (r < '2' || r > '7') {
			return false
		}
	}
	return true
}

// UploadPatternProjectObject stores one complete prototype ZIP as a private immutable object.
func (b *Bucket) UploadPatternProjectObject(ctx context.Context, projectID string, payload []byte) (string, error) {
	if !validPatternProjectID(projectID) {
		return "", fmt.Errorf("%w: project id %q is not base32-128", ErrInvalidPatternProjectObject, projectID)
	}
	if len(payload) == 0 {
		return "", fmt.Errorf("%w: empty payload", ErrInvalidPatternProjectObject)
	}
	if len(payload) > entity.PatternProjectMaxPayloadBytes {
		return "", fmt.Errorf("%w: %d bytes", ErrPatternProjectObjectTooLarge, len(payload))
	}
	entropy, err := archiveKeyEntropy()
	if err != nil {
		return "", err
	}
	root, err := b.Config.teamObjectRoot(ctx)
	if err != nil {
		return "", err
	}
	key := root + PatternProjectSegment + "/" + projectID + "/" + entropy + ".zip"
	if _, err := b.put(ctx, key, bytes.NewReader(payload), int64(len(payload)), minio.PutObjectOptions{
		ContentType:  string(contentTypeZIP),
		CacheControl: "private, max-age=600",
	}, false); err != nil {
		slog.Default().ErrorContext(ctx, "can't upload pattern project",
			slog.String("key", key), slog.String("err", err.Error()))
		return "", fmt.Errorf("upload pattern project %q: %w", key, err)
	}
	return key, nil
}

// GetPatternProjectObject reads only a key previously stored on a pattern_project revision row.
func (b *Bucket) GetPatternProjectObject(ctx context.Context, objectKey string) ([]byte, error) {
	key := strings.Trim(strings.TrimSpace(objectKey), "/")
	if !isManagedKeyInSegment(key, PatternProjectSegment) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidPatternProjectObject, objectKey)
	}
	if err := b.refuseForeignKey(ctx, key); err != nil {
		return nil, err
	}
	obj, err := b.Client.GetObject(ctx, b.S3BucketName, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("get pattern project %q: %w", key, err)
	}
	defer obj.Close()
	info, err := obj.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat pattern project %q: %w", key, err)
	}
	if info.Size <= 0 || info.Size > entity.PatternProjectMaxPayloadBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrPatternProjectObjectTooLarge, info.Size)
	}
	payload, err := io.ReadAll(io.LimitReader(obj, entity.PatternProjectMaxPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read pattern project %q: %w", key, err)
	}
	if len(payload) > entity.PatternProjectMaxPayloadBytes {
		return nil, fmt.Errorf("%w: over %d bytes", ErrPatternProjectObjectTooLarge, entity.PatternProjectMaxPayloadBytes)
	}
	return payload, nil
}

// RemovePatternProjectObjects best-effort removes only objects in this feature's own segment.
func (b *Bucket) RemovePatternProjectObjects(ctx context.Context, objectKeys ...string) error {
	for _, objectKey := range objectKeys {
		key := strings.Trim(strings.TrimSpace(objectKey), "/")
		if key != "" && !isManagedKeyInSegment(key, PatternProjectSegment) {
			return fmt.Errorf("%w: %q", ErrInvalidPatternProjectObject, objectKey)
		}
	}
	return b.RemoveObjectsByKeys(ctx, objectKeys...)
}
