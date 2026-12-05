package admin

import (
	"database/sql"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Sharing a folder needs folder write AND the folder's creator (or full access).
func TestSetLibraryFolderAccessCircle(t *testing.T) {
	t.Run("read only never reaches the store", func(t *testing.T) {
		s := &Server{repo: mocks.NewMockRepository(t)}
		_, err := s.SetLibraryFolderAccess(readOnlyCtx(), &pb_admin.SetLibraryFolderAccessRequest{FolderId: 1, Level: "link"})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = s.RotateLibraryFolderLink(readOnlyCtx(), &pb_admin.RotateLibraryFolderLinkRequest{FolderId: 1})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	})
	t.Run("people is not a folder level", func(t *testing.T) {
		s := &Server{repo: mocks.NewMockRepository(t)}
		_, err := s.SetLibraryFolderAccess(filesWriterCtx(), &pb_admin.SetLibraryFolderAccessRequest{FolderId: 1, Level: "people"})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
	t.Run("not the creator", func(t *testing.T) {
		repo, lib, adm := libraryRepo(t)
		lib.EXPECT().GetFolder(mock.Anything, 4).Return(&entity.LibraryFolder{Id: 4, CreatedById: sql.NullInt64{Int64: 9, Valid: true}}, nil)
		adm.EXPECT().GetAdminByUsername(mock.Anything, "kirill").Return(&entity.Admin{Id: 7, Username: "kirill"}, nil)
		s := &Server{repo: repo}
		_, err := s.SetLibraryFolderAccess(filesWriterCtx(), &pb_admin.SetLibraryFolderAccessRequest{FolderId: 4, Level: "link"})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	})
	t.Run("creator shares", func(t *testing.T) {
		repo, lib, adm := libraryRepo(t)
		lib.EXPECT().GetFolder(mock.Anything, 4).Return(&entity.LibraryFolder{Id: 4, CreatedById: sql.NullInt64{Int64: 7, Valid: true}}, nil)
		adm.EXPECT().GetAdminByUsername(mock.Anything, "kirill").Return(&entity.Admin{Id: 7, Username: "kirill"}, nil)
		lib.EXPECT().SetFolderAccess(mock.Anything, 4, entity.LibraryFolderAccessLink, 0, "kirill").Return(&entity.LibraryFolderAccess{
			FolderId: 4, Level: entity.LibraryFolderAccessLink,
			Link: &entity.LibraryFolderPublicAccess{FolderId: 4, Epoch: 2},
		}, nil)
		s := &Server{repo: repo}
		resp, err := s.SetLibraryFolderAccess(contentWriterCtx(), &pb_admin.SetLibraryFolderAccessRequest{FolderId: 4, Level: "link"})
		require.NoError(t, err)
		require.Equal(t, "link", resp.GetAccess().GetLevel())
		require.NotNil(t, resp.GetAccess().GetLink())
	})
	t.Run("missing folder is not found", func(t *testing.T) {
		repo, lib, _ := libraryRepo(t)
		lib.EXPECT().GetFolder(mock.Anything, 5).Return(nil, entity.ErrFolderNotFound)
		s := &Server{repo: repo}
		ctx := authsrv.PutAdminUsername(libraryCtx(&authsrv.AdminAuthz{Super: true}, libraryBothFeatures...), "kirill")
		_, err := s.RotateLibraryFolderLink(ctx, &pb_admin.RotateLibraryFolderLinkRequest{FolderId: 5})
		require.Equal(t, codes.NotFound, status.Code(err))
	})
}

// The url is shown only while the folder is at level link.
func TestFolderLinkURLOnlyAtLink(t *testing.T) {
	s := &Server{}
	link := &entity.LibraryFolderPublicAccess{FolderId: 4, Epoch: 1}
	require.Empty(t, s.folderLinkURL(readOnlyCtx(), entity.LibraryFolderAccessTeam, link))
	require.Empty(t, s.folderLinkURL(readOnlyCtx(), entity.LibraryFolderAccessLink, nil))
}
