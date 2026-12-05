package admin

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Tech card pattern mirrors (0492, store/techcardfiles): library_file rows that share a pattern
// version's object under tech-card-patterns/ instead of a private library object. The private
// library presign and read refuse that segment by design, so these rows are signed and read the way
// the tech card signs and reads its patterns: pattern tokens (/api/p/…) and the stored URL.

// patternMirrorURLsTTL is when the client should ask again. A pattern token's expiry lives in its
// row, not in the url, so the urls outlast this; it only keeps the refresh rhythm of other files.
const patternMirrorURLsTTL = 6 * time.Hour

// errPatternMirrorLink: a pattern mirror cannot get a public link (/api/f signs library objects
// only).
const errPatternMirrorLink = "pattern_file_link"

// signPatternMirrors mints the urls of the mirror rows among files in one batch, keyed by file id.
// Rows that are not mirrors are skipped; a nil pattern service mints nothing.
func (s *Server) signPatternMirrors(ctx context.Context, files []*entity.LibraryFile) map[int]*pb_common.TechCardSizePattern {
	out := map[int]*pb_common.TechCardSizePattern{}
	var ps []*pb_common.TechCardSizePattern
	for _, f := range files {
		if f == nil || !f.IsPatternMirror() {
			continue
		}
		p := &pb_common.TechCardSizePattern{Url: f.SourceURL.String, Filename: f.FileName}
		out[f.Id] = p
		ps = append(ps, p)
	}
	if len(ps) > 0 {
		s.patternURLs.FillTechCardPatternURLs(ctx, s.patternURLsBaseURL, ps)
	}
	return out
}

// withPatternMirrorURLs sets the view url (inline-safe types only, as for every library file), the
// download url and the preview of a mirror row from its minted pattern urls.
func (s *Server) withPatternMirrorURLs(ctx context.Context, f *entity.LibraryFile, p *pb_common.TechCardSizePattern, pb *pb_admin.LibraryFile) *pb_admin.LibraryFile {
	if pb == nil {
		return pb
	}
	if p != nil {
		if p.GetViewUrl() != "" && dto.IsInlineSafeContentType(f.ContentType) {
			pb.Url = p.GetViewUrl()
		}
		pb.DownloadUrl = p.GetDownloadUrl()
		if pb.Url != "" || pb.DownloadUrl != "" {
			pb.UrlsExpireAt = timestamppb.New(time.Now().UTC().Add(patternMirrorURLsTTL))
		}
	}
	// A preview a person uploaded for the row is an ordinary private library object.
	s.withLibraryPreviewURL(ctx, f, pb)
	return pb
}

// readLibraryFileWithin reads a library file's bytes up to limit (bucket.ErrLibraryObjectTooLarge
// above it): the private library object, or for a pattern mirror the pattern's stored object.
func (s *Server) readLibraryFileWithin(ctx context.Context, f *entity.LibraryFile, limit int64) ([]byte, error) {
	if !f.IsPatternMirror() {
		return s.bucket.GetLibraryObjectWithin(ctx, f.ObjectKey, limit)
	}
	rc, size, err := bucket.OpenStoredObject(ctx, s.bucket, f.SourceURL.String)
	if err != nil {
		return nil, fmt.Errorf("open pattern object: %w", err)
	}
	defer func() { _ = rc.Close() }()
	if size > limit {
		return nil, bucket.ErrLibraryObjectTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read pattern object: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, bucket.ErrLibraryObjectTooLarge
	}
	return data, nil
}
