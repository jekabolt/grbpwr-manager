package admin

import (
	"context"
	"database/sql"
	"testing"
	"time"

	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// libraryServer resolves file 7 the way the card does, through GetFileById. No task is involved:
// a save from the library must never need an attachment.
func libraryServer(t *testing.T, row *entity.LibraryFile, rowErr error, fs *mocks.MockFileStore, save func(*mocks.MockFiles)) *Server {
	t.Helper()
	lib := mocks.NewMockFiles(t)
	lib.EXPECT().GetFileById(mock.Anything, 7).Return(row, rowErr)
	if save != nil {
		save(lib)
	}
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Files().Return(lib)
	return &Server{repo: repo, bucket: fs}
}

func libSaveReq(content []byte) *pb_admin.SaveLibraryFileContentRequest {
	return &pb_admin.SaveLibraryFileContentRequest{FileId: 7, Content: content, BaseSha256: "base-sha"}
}

func TestGetLibraryFileContentCarriesTheSaveBase(t *testing.T) {
	stamp := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	row := sheetFile("plan.xlsx")
	row.ContentUpdatedBy = "anna"
	row.ContentUpdatedAt = sql.NullTime{Time: stamp, Valid: true}
	fs := mocks.NewMockFileStore(t)
	fs.EXPECT().GetLibraryObjectWithin(mock.Anything, taskFileKey, int64(taskFileViewLimit)).Return([]byte("xlsx"), nil)
	s := libraryServer(t, &row, nil, fs, nil)

	resp, err := s.GetLibraryFileContent(context.Background(), &pb_admin.GetLibraryFileContentRequest{Id: 7})
	require.NoError(t, err)
	require.Equal(t, []byte("xlsx"), resp.GetContent())
	require.Equal(t, "base-sha", resp.GetSha256())
	require.Equal(t, "anna", resp.GetLastEditedBy())
	require.True(t, resp.GetLastEditedAt().AsTime().Equal(stamp))
}

func TestGetLibraryFileContentTooLargeStillCarriesTheBase(t *testing.T) {
	row := sheetFile("plan.xlsx")
	row.SizeBytes = taskFileViewLimit + 1
	s := libraryServer(t, &row, nil, mocks.NewMockFileStore(t), nil)

	resp, err := s.GetLibraryFileContent(context.Background(), &pb_admin.GetLibraryFileContentRequest{Id: 7})
	require.NoError(t, err)
	require.True(t, resp.GetTooLarge())
	require.Equal(t, "base-sha", resp.GetSha256())
}

func TestSaveLibraryFileContentSuccess(t *testing.T) {
	content := xlsxBytes(t)
	row := sheetFile("plan.xlsx")
	fs := mocks.NewMockFileStore(t)
	expectUpload(fs, content, savedSheetType, "xlsx")
	fs.EXPECT().RemoveObjectsByKeys(mock.Anything, taskFileKey).Return(nil)
	s := libraryServer(t, &row, nil, fs, func(lib *mocks.MockFiles) {
		lib.EXPECT().SaveFileContent(mock.Anything, entity.LibraryFileContentSave{
			FileId: 7, BaseSha256: "base-sha", ObjectKey: savedTaskFileKey, Sha256: "new-sha", SizeBytes: int64(len(content)), EditedBy: "pasha",
		}).Return(&entity.LibraryFileContentSaveResult{CurrentSha256: "new-sha", LastEditedBy: "pasha", PreviousObjectKey: taskFileKey}, nil)
	})

	resp, err := s.SaveLibraryFileContent(ctxAs("pasha", false, filesWrite), libSaveReq(content))
	require.NoError(t, err)
	require.False(t, resp.GetConflict())
	require.Equal(t, "new-sha", resp.GetCurrentSha256())
	require.Equal(t, "pasha", resp.GetLastEditedBy())
}

func TestSaveLibraryFileContentConflictWritesNothing(t *testing.T) {
	content := xlsxBytes(t)
	row := sheetFile("plan.xlsx")
	fs := mocks.NewMockFileStore(t)
	expectUpload(fs, content, savedSheetType, "xlsx")
	fs.EXPECT().RemoveObjectsByKeys(mock.Anything, savedTaskFileKey).Return(nil)
	s := libraryServer(t, &row, nil, fs, func(lib *mocks.MockFiles) {
		lib.EXPECT().SaveFileContent(mock.Anything, mock.Anything).
			Return(&entity.LibraryFileContentSaveResult{Conflict: true, CurrentSha256: "their-sha", LastEditedBy: "oleg"}, nil)
	})

	resp, err := s.SaveLibraryFileContent(ctxAs("pasha", false, filesWrite), libSaveReq(content))
	require.NoError(t, err)
	require.True(t, resp.GetConflict())
	require.Equal(t, "their-sha", resp.GetCurrentSha256())
	require.Equal(t, "oleg", resp.GetLastEditedBy())
}

// These answer before the bucket: no upload is declared, so one would fail the test.
func TestSaveLibraryFileContentRefusals(t *testing.T) {
	t.Run("hidden or unknown", func(t *testing.T) {
		s := libraryServer(t, nil, sql.ErrNoRows, mocks.NewMockFileStore(t), nil)
		_, err := s.SaveLibraryFileContent(ctxAs("pasha", false, filesWrite), libSaveReq([]byte("a")))
		require.Equal(t, codes.NotFound, status.Code(err))
	})
	t.Run("not a sheet", func(t *testing.T) {
		row := sheetFile("photo.jpg")
		s := libraryServer(t, &row, nil, mocks.NewMockFileStore(t), nil)
		_, err := s.SaveLibraryFileContent(ctxAs("pasha", false, filesWrite), libSaveReq([]byte("a")))
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	})
	t.Run("no id", func(t *testing.T) {
		_, err := (&Server{}).SaveLibraryFileContent(context.Background(), &pb_admin.SaveLibraryFileContentRequest{})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}
