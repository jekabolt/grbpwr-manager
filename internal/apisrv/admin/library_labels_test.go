package admin

import (
	"errors"
	"fmt"
	"testing"

	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLabelLibraryItemsErrorWords(t *testing.T) {
	cases := []struct {
		err  error
		code codes.Code
		msg  string
	}{
		{entity.ErrLibraryLabelFileNotFound, codes.InvalidArgument, "file_not_found"},
		{entity.ErrLibraryLabelMediaNotFound, codes.InvalidArgument, "media_not_found"},
		{entity.ErrFolderNotFound, codes.InvalidArgument, "folder_not_found"},
		{entity.ErrFolderTopicNotFound, codes.InvalidArgument, "topic_not_found"},
		{entity.ErrFolderColorInvalid, codes.InvalidArgument, "bad_color"},
		{entity.ErrLibraryLabelTopicConflict, codes.InvalidArgument, "topic_conflict"},
		{errors.New("boom"), codes.Internal, "can't label items"},
	}
	for _, tc := range cases {
		repo, lib, _ := libraryRepo(t)
		lib.EXPECT().LabelItems(mock.Anything, mock.Anything).Return(nil, fmt.Errorf("store: %w", tc.err))
		s := &Server{repo: repo}
		_, err := s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{
			FileIds: []int32{1}, FolderIds: []int32{2}, SetColor: true, Color: "blue",
		})
		require.Equal(t, tc.code, status.Code(err), "%v", tc.err)
		require.Equal(t, tc.msg, status.Convert(err).Message(), "%v", tc.err)
	}
}

func TestLabelLibraryItemsPassesDeltasAndAnswersIds(t *testing.T) {
	repo, lib, _ := libraryRepo(t)
	lib.EXPECT().LabelItems(mock.Anything, entity.LibraryLabelChange{
		FileIds: []int{3}, MediaIds: []int{7}, FolderIds: []int{4}, SetColor: true, Color: "",
		AddTopicIds: []int{5}, NewTopics: []string{"shoot", "shoot"}, RemoveTopicIds: []int{6},
	}).Return([]int{9, 9}, nil)
	s := &Server{repo: repo}
	ctx := libraryCallerCtx(rbac.SectionFiles, string(entity.AccessWrite), rbac.SectionContent, string(entity.AccessWrite))
	out, err := s.LabelLibraryItems(ctx, &pb_admin.LabelLibraryItemsRequest{
		FileIds: []int32{3}, MediaIds: []int32{7}, FolderIds: []int32{4}, SetColor: true,
		AddTopicIds: []int32{5}, NewTopics: []string{" shoot ", "shoot"}, RemoveTopicIds: []int32{6},
	})
	require.NoError(t, err)
	require.Equal(t, []int32{9, 9}, out.GetNewTopicIds())
}

func TestLabelLibraryItemsGatesNeverReachTheStore(t *testing.T) {
	s := &Server{repo: mocks.NewMockRepository(t)}
	check := func(name string, code codes.Code, err error) {
		t.Helper()
		require.Equal(t, code, status.Code(err), name)
	}
	_, err := s.LabelLibraryItems(readOnlyCtx(), &pb_admin.LabelLibraryItemsRequest{FolderIds: []int32{1}, SetColor: true})
	check("read only", codes.PermissionDenied, err)
	// content:write labels folders, but files and new topics need files write.
	_, err = s.LabelLibraryItems(contentWriterCtx(), &pb_admin.LabelLibraryItemsRequest{FileIds: []int32{1}, SetColor: true})
	check("content writer on files", codes.PermissionDenied, err)
	_, err = s.LabelLibraryItems(contentWriterCtx(), &pb_admin.LabelLibraryItemsRequest{FolderIds: []int32{1}, NewTopics: []string{"x"}})
	check("content writer typing a topic", codes.PermissionDenied, err)
	// photos need media write: a files writer may not label them, alone or mixed with files.
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{MediaIds: []int32{1}, SetColor: true})
	check("files writer on photos", codes.PermissionDenied, err)
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{FileIds: []int32{1}, MediaIds: []int32{2}, SetColor: true})
	check("files writer on files and photos", codes.PermissionDenied, err)
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{
		MediaIds: make([]int32, maxLibraryMoveRefs), FileIds: []int32{1}, SetColor: true})
	check("photos count toward the cap", codes.InvalidArgument, err)
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{SetColor: true})
	check("no items", codes.InvalidArgument, err)
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{FileIds: []int32{1}})
	check("nothing to change", codes.InvalidArgument, err)
	_, err = s.LabelLibraryItems(filesWriterCtx(), &pb_admin.LabelLibraryItemsRequest{FileIds: []int32{1}, NewTopics: []string{"  "}})
	check("blank topic name", codes.InvalidArgument, err)
}

func TestLabelLibraryItemsContentWriterLabelsPhotos(t *testing.T) {
	repo, lib, _ := libraryRepo(t)
	lib.EXPECT().LabelItems(mock.Anything, entity.LibraryLabelChange{
		FileIds: []int{}, MediaIds: []int{1, 2}, FolderIds: []int{}, SetColor: true, Color: "red",
		AddTopicIds: []int{3}, NewTopics: []string{}, RemoveTopicIds: []int{},
	}).Return([]int{}, nil)
	s := &Server{repo: repo}
	_, err := s.LabelLibraryItems(contentWriterCtx(), &pb_admin.LabelLibraryItemsRequest{
		MediaIds: []int32{1, 2}, SetColor: true, Color: "red", AddTopicIds: []int32{3},
	})
	require.NoError(t, err)
}

func TestLabelLibraryItemsContentWriterLabelsFolders(t *testing.T) {
	repo, lib, _ := libraryRepo(t)
	lib.EXPECT().LabelItems(mock.Anything, mock.Anything).Return([]int{}, nil)
	s := &Server{repo: repo}
	_, err := s.LabelLibraryItems(contentWriterCtx(), &pb_admin.LabelLibraryItemsRequest{
		FolderIds: []int32{1}, SetColor: true, Color: "red", AddTopicIds: []int32{2},
	})
	require.NoError(t, err)
}
