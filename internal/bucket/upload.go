package bucket

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
)

const (
	// maxImagePayloadBytes is the maximum allowed size of a base64-encoded image string (~20 MB decoded).
	maxImagePayloadBytes = 28 * 1024 * 1024 // base64 overhead is ~1.37x, so 28 MB covers 20 MB decoded
	// maxRawImagePayloadBytes is the same ceiling expressed for a RAW (already decoded)
	// payload — the verbatim path (UploadContentImageVerbatim) never sees the base64
	// envelope. Base64 expands by exactly 4/3, so this is maxImagePayloadBytes×3/4 and the
	// two paths admit the same pictures.
	maxRawImagePayloadBytes = maxImagePayloadBytes / 4 * 3
	// MaxVerbatimImageBytes — the verbatim path's byte ceiling, EXPORTED so a producer that encodes
	// a picture for it (designgen's composites) can choose a format that will be accepted BEFORE the
	// upload rather than learn it from a refusal after a paid generation.
	MaxVerbatimImageBytes = maxRawImagePayloadBytes
	// maxImageDimension is the maximum allowed width or height of a decoded image in pixels.
	maxImageDimension = 12000
	// maxVideoPayloadBytes is the maximum allowed size of a raw video payload.
	maxVideoPayloadBytes = 50 * 1024 * 1024
)

// UploadContentImage decodes a base64 image and uploads full-size, compressed, and thumbnail
// variants to S3. Supported content types: image/jpeg, image/png, image/webp.
func (b *Bucket) UploadContentImage(ctx context.Context, rawB64Image, folder, imageName string) (*pb_common.MediaFull, error) {
	if len(rawB64Image) == 0 {
		return nil, fmt.Errorf("image payload is empty")
	}
	if len(rawB64Image) > maxImagePayloadBytes {
		return nil, fmt.Errorf("image payload too large: %d bytes, max %d bytes", len(rawB64Image), maxImagePayloadBytes)
	}

	raw, declaredCT, err := rawImageFromString(rawB64Image)
	if err != nil {
		return nil, fmt.Errorf("failed to decode base64 image: %v", err)
	}
	return b.uploadContentImageRaw(ctx, raw, declaredCT, folder, imageName)
}

// replaceTargetKey carries the media row a ReplaceContentImage call writes into, from the public
// entry point down to recordMedia. A context value rather than a parameter: the pipeline forks into
// three paths (WebP re-encode, animated GIF, verbatim) and every one of them ends in recordMedia, so
// the target rides along instead of being threaded through each signature. Only ReplaceContentImage
// sets it; the key is unexported.
type replaceTargetKey struct{}

// ReplaceContentImage is UploadContentImage into an EXISTING media row (a rotated photo): the same
// decode, ceilings and variants under fresh object keys — never the old keys, the CDN keeps serving
// what it cached for them — and then the row's picture columns are rewritten in place. The old
// objects stay where they are. A missing row wraps entity.ErrMediaNotFound and the objects just
// uploaded are removed (the same cleanup a failed insert gets).
func (b *Bucket) ReplaceContentImage(ctx context.Context, mediaID int, rawB64Image, folder, imageName string) (*pb_common.MediaFull, error) {
	if mediaID <= 0 {
		return nil, fmt.Errorf("media id must be positive, got %d", mediaID)
	}
	return b.UploadContentImage(context.WithValue(ctx, replaceTargetKey{}, mediaID), rawB64Image, folder, imageName)
}

// recordMedia is the last step of every raster path: a new row, or — under ReplaceContentImage —
// the target row rewritten. It answers the row's id either way.
func (b *Bucket) recordMedia(ctx context.Context, m *entity.MediaItem) (int, error) {
	if id, ok := ctx.Value(replaceTargetKey{}).(int); ok && id > 0 {
		if err := b.ms.ReplaceMediaPicture(ctx, id, m); err != nil {
			return 0, err
		}
		return id, nil
	}
	return b.ms.AddMedia(ctx, m)
}

// UploadContentImageBytes is UploadContentImage for bytes that never had a base64 envelope (a direct
// upload's staged object): the same re-encoding pipeline, the same ceilings expressed for a raw
// payload (maxRawImagePayloadBytes, the verbatim path's number). declaredContentType only names the
// payload in a refusal; the format is sniffed from the bytes.
func (b *Bucket) UploadContentImageBytes(ctx context.Context, raw []byte, declaredContentType, folder, imageName string) (*pb_common.MediaFull, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("image payload is empty")
	}
	if len(raw) > maxRawImagePayloadBytes {
		return nil, fmt.Errorf("image payload too large: %d bytes, max %d bytes", len(raw), maxRawImagePayloadBytes)
	}
	return b.uploadContentImageRaw(ctx, raw, ContentType(declaredContentType), folder, imageName)
}

// uploadContentImageRaw is the shared core of both entry points above.
func (b *Bucket) uploadContentImageRaw(ctx context.Context, raw []byte, declaredCT ContentType, folder, imageName string) (*pb_common.MediaFull, error) {
	// Animated GIFs are stored verbatim: the WebP re-encode path below would flatten
	// them to a single frame, so they'd stop animating in emails and the media library.
	if sniffImageType(raw) == contentTypeGIF {
		return b.uploadRawImageObj(ctx, raw, contentTypeGIF, folder, imageName)
	}

	img, err := decodeImage(raw, declaredCT)
	if err != nil {
		return nil, fmt.Errorf("failed to decode base64 image: %v", err)
	}

	bounds := img.Bounds()
	if bounds.Dx() > maxImageDimension || bounds.Dy() > maxImageDimension {
		return nil, fmt.Errorf("image dimensions %dx%d exceed maximum allowed %dpx", bounds.Dx(), bounds.Dy(), maxImageDimension)
	}

	return b.uploadImageObj(ctx, img, folder, imageName)
}

// UploadContentVideo uploads a raw video payload to S3. Supported content types: video/mp4, video/webm.
func (b *Bucket) UploadContentVideo(ctx context.Context, raw []byte, folder, videoName string, contentType string) (*pb_common.MediaFull, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("video payload is empty")
	}
	if len(raw) > maxVideoPayloadBytes {
		return nil, fmt.Errorf("video payload too large: %d bytes, max %d bytes", len(raw), maxVideoPayloadBytes)
	}
	return b.uploadVideoObj(ctx, raw, folder, videoName, contentType)
}
