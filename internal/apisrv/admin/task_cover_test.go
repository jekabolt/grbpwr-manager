package admin

import (
	"context"
	"errors"
	"testing"
	"time"

	mocks "github.com/jekabolt/grbpwr-manager/internal/dependency/mocks"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func coverFile(id int, contentType string) entity.LibraryFile {
	return entity.LibraryFile{Id: id, LibraryFileInsert: entity.LibraryFileInsert{
		ObjectKey: "files-library/k", FileName: "f", ContentType: contentType,
	}}
}

// A task with media keeps its media cover; a task without takes its first library picture, skipping
// a pdf before it; a task with only non-pictures gets nothing.
func TestTaskCoverFilesPicksFirstPictureOfTasksWithoutMedia(t *testing.T) {
	lib := mocks.NewMockFiles(t)
	lib.EXPECT().ListFilesByIds(mock.Anything, []int{1, 2, 3, 4}).Return([]entity.LibraryFile{
		coverFile(1, "application/pdf"), coverFile(2, "image/png"), coverFile(3, "image/jpeg"),
		coverFile(4, "image/vnd.dxf"),
	}, nil)
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Files().Return(lib)
	fs := mocks.NewMockFileStore(t)
	fs.EXPECT().PresignLibraryObject(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return("https://signed", time.Now().Add(time.Hour), nil)
	s := &Server{repo: repo, bucket: fs}

	tasks := []entity.Task{coverTask(10, 9), coverTask(11, 1, 2, 3), coverTask(12, 4), coverTask(13)}
	tasks[0].Media = []entity.MediaFull{{}}
	got := s.taskCoverFiles(context.Background(), tasks)
	require.Len(t, got, 1)
	require.EqualValues(t, 2, got[11].GetId())
	require.Equal(t, "https://signed", got[11].GetUrl())
}

func TestTaskCoverFilesLookupFailureKeepsTheList(t *testing.T) {
	lib := mocks.NewMockFiles(t)
	lib.EXPECT().ListFilesByIds(mock.Anything, []int{5}).Return(nil, errors.New("boom"))
	repo := mocks.NewMockRepository(t)
	repo.EXPECT().Files().Return(lib)
	s := &Server{repo: repo}
	require.Nil(t, s.taskCoverFiles(context.Background(), []entity.Task{coverTask(1, 5)}))
}

func TestTaskCoverFilesNoFilesNoLookup(t *testing.T) {
	s := &Server{repo: mocks.NewMockRepository(t)}
	require.Nil(t, s.taskCoverFiles(context.Background(), []entity.Task{coverTask(1)}))
}

func coverTask(id int, fileIds ...int) entity.Task {
	t := entity.Task{Id: id}
	t.FileIds = fileIds
	return t
}
