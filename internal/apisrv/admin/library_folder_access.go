package admin

import (
	"context"
	"errors"
	"log/slog"
	"time"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// FOLDER SHARE LINK (0495, folder-share lane): a folder shared like a file. Levels team | link; the
// link is the file link's twin (epoch, revoked_at, expiry) and opens /api/fd/{token}, a public page
// listing every file and photo in the folder's subtree, read live.
//
// The circle that may change it: folder write (media:write or files:write) AND the folder's creator
// or a full-access account. Folder write alone is held by everyone who works with the library;
// publishing someone else's folder to the internet is not what each of them should be able to do —
// the same reasoning as the file's uploader | owner | super circle.

const libraryFolderAccessMsg = "folder access is changed by the folder's creator or a super admin"

// folderLinkURL mints the public url — only while the folder is at level `link`.
func (s *Server) folderLinkURL(ctx context.Context, level entity.LibraryFolderAccessLevel, link *entity.LibraryFolderPublicAccess) string {
	if level != entity.LibraryFolderAccessLink || link == nil {
		return ""
	}
	return s.fileLinks.FolderLinkURLContext(ctx, link.FolderId, link.Epoch)
}

func folderPublicLinkToPb(row *entity.LibraryFolderPublicAccess, url string) *pb_admin.LibraryFilePublicLink {
	if row == nil {
		return nil
	}
	link := &pb_admin.LibraryFilePublicLink{
		Url:         url,
		Revoked:     row.RevokedAt.Valid,
		AccessCount: int32(min(row.AccessCount, int64(1<<31-1))),
	}
	if row.ExpiresAt.Valid {
		link.ExpiresAt = timestamppb.New(row.ExpiresAt.Time)
		link.Expired = time.Now().UTC().After(row.ExpiresAt.Time)
	}
	if row.LastAccessAt.Valid {
		link.LastAccessAt = timestamppb.New(row.LastAccessAt.Time)
	}
	return link
}

func (s *Server) folderAccessToPb(ctx context.Context, a *entity.LibraryFolderAccess) *pb_admin.LibraryFileAccess {
	if a == nil {
		return nil
	}
	return &pb_admin.LibraryFileAccess{
		Level: string(a.Level),
		Link:  folderPublicLinkToPb(a.Link, s.folderLinkURL(ctx, a.Level, a.Link)),
	}
}

func parseLibraryFolderAccessLevel(v string) (entity.LibraryFolderAccessLevel, error) {
	switch entity.LibraryFolderAccessLevel(v) {
	case entity.LibraryFolderAccessTeam, entity.LibraryFolderAccessLink:
		return entity.LibraryFolderAccessLevel(v), nil
	}
	return "", errors.New("level must be team or link")
}

// mayShareLibraryFolder: folder write plus creator-or-full-access (see the block comment).
func (s *Server) mayShareLibraryFolder(ctx context.Context, folderID int) error {
	if err := requireFolderWrite(ctx); err != nil {
		return err
	}
	f, err := s.repo.Library().GetFolder(ctx, folderID)
	if err != nil {
		return libraryFolderFail(ctx, "share", err)
	}
	if az, ok := authsrv.GetAdminAuthz(ctx); ok && az.FullAccess() {
		return nil
	}
	if me := s.callerAdminID(ctx); me > 0 && f.CreatedById.Valid && int(f.CreatedById.Int64) == me {
		return nil
	}
	return status.Error(codes.PermissionDenied, libraryFolderAccessMsg)
}

// GetLibraryFolderAccess returns the folder's level and link.
func (s *Server) GetLibraryFolderAccess(ctx context.Context, req *pb_admin.GetLibraryFolderAccessRequest) (*pb_admin.GetLibraryFolderAccessResponse, error) {
	if _, err := libraryReadAccess(ctx); err != nil {
		return nil, err
	}
	if req.GetId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "folder id is required")
	}
	access, err := s.repo.Library().GetFolderAccess(ctx, int(req.GetId()))
	if err != nil {
		return nil, libraryFolderFail(ctx, "get access of", err)
	}
	return &pb_admin.GetLibraryFolderAccessResponse{Access: s.folderAccessToPb(ctx, access)}, nil
}

// SetLibraryFolderAccess sets team | link (with an optional link ttl in hours).
func (s *Server) SetLibraryFolderAccess(ctx context.Context, req *pb_admin.SetLibraryFolderAccessRequest) (*pb_admin.SetLibraryFolderAccessResponse, error) {
	if req.GetFolderId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "folder id is required")
	}
	level, err := parseLibraryFolderAccessLevel(req.GetLevel())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	ttl, err := dto.ValidateLibraryFileLinkTTL(req.GetLinkTtl())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	folderID := int(req.GetFolderId())
	if err := s.mayShareLibraryFolder(ctx, folderID); err != nil {
		return nil, err
	}
	access, err := s.repo.Library().SetFolderAccess(ctx, folderID, level, ttl, authsrv.GetAdminUsername(ctx))
	if err != nil {
		return nil, libraryFolderFail(ctx, "set access of", err)
	}
	slog.Default().InfoContext(ctx, "library folder access set",
		slog.Int("folder_id", folderID), slog.String("level", string(level)),
		slog.String("actor", authsrv.GetAdminUsername(ctx)))
	return &pb_admin.SetLibraryFolderAccessResponse{Access: s.folderAccessToPb(ctx, access)}, nil
}

// RotateLibraryFolderLink mints a new folder link and kills every earlier one at once.
func (s *Server) RotateLibraryFolderLink(ctx context.Context, req *pb_admin.RotateLibraryFolderLinkRequest) (*pb_admin.RotateLibraryFolderLinkResponse, error) {
	if req.GetFolderId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "folder id is required")
	}
	folderID := int(req.GetFolderId())
	if err := s.mayShareLibraryFolder(ctx, folderID); err != nil {
		return nil, err
	}
	row, err := s.repo.Library().RotateFolderLink(ctx, folderID)
	if err != nil {
		return nil, libraryFolderFail(ctx, "rotate link of", err)
	}
	access, err := s.repo.Library().GetFolderAccess(ctx, folderID)
	if err != nil {
		return nil, libraryFolderFail(ctx, "rotate link of", err)
	}
	slog.Default().InfoContext(ctx, "library folder link rotated",
		slog.Int("folder_id", folderID), slog.String("actor", authsrv.GetAdminUsername(ctx)))
	return &pb_admin.RotateLibraryFolderLinkResponse{
		Link: folderPublicLinkToPb(row, s.folderLinkURL(ctx, access.Level, row)),
	}, nil
}

// sharedLibraryFoldersPb is the folders part of the shared витрина (level `link` only).
func (s *Server) sharedLibraryFoldersPb(ctx context.Context) ([]*pb_admin.SharedLibraryFolder, error) {
	rows, err := s.repo.Library().ListSharedFolders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*pb_admin.SharedLibraryFolder, 0, len(rows))
	for i := range rows {
		r := rows[i]
		item := &pb_admin.SharedLibraryFolder{
			Folder:    libraryFolderToPb(r.Folder),
			Link:      folderPublicLinkToPb(&r.Link, s.folderLinkURL(ctx, r.Folder.AccessLevel, &r.Link)),
			SharedBy:  r.Link.SharedBy,
			FileCount: int32(r.FileCount),
		}
		if r.Link.SharedAt.Valid {
			item.SharedAt = timestamppb.New(r.Link.SharedAt.Time)
		}
		out = append(out, item)
	}
	return out, nil
}
