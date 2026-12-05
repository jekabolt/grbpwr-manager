package admin

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LabelLibraryItems puts the same colour / topic deltas on a set of library files and folders in one
// transaction. Gating follows the two writes it generalises: folders need FolderWrite (as
// SetLibraryFolderLabels), files need files write (as AssignLibraryFileTopics), and a topic typed on
// the fly edits the files topic vocabulary, so it needs files write too.
func (s *Server) LabelLibraryItems(ctx context.Context, req *pb_admin.LabelLibraryItemsRequest) (*pb_admin.LabelLibraryItemsResponse, error) {
	acc := libraryAccessOf(ctx)
	if !acc.FolderWrite() {
		return nil, status.Error(codes.PermissionDenied, entity.ErrLibraryNoSection.Error())
	}
	if len(req.GetFileIds())+len(req.GetFolderIds()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "file_ids or folder_ids are required")
	}
	if len(req.GetFileIds())+len(req.GetFolderIds()) > maxLibraryMoveRefs {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d items per call", maxLibraryMoveRefs)
	}
	if !req.GetSetColor() && len(req.GetAddTopicIds())+len(req.GetNewTopics())+len(req.GetRemoveTopicIds()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "nothing to change")
	}
	if (len(req.GetFileIds()) > 0 || len(req.GetNewTopics()) > 0) && !acc.CanWrite(entity.LibrarySourceFile) {
		return nil, status.Error(codes.PermissionDenied, "no write access to every item")
	}
	newTopics := make([]string, 0, len(req.GetNewTopics()))
	for _, n := range req.GetNewTopics() {
		// Not deduped: the answer carries one id per requested name, in request order.
		name, err := dto.ValidateLibraryTopicName(n)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		newTopics = append(newTopics, name)
	}
	ids, err := s.repo.Library().LabelItems(ctx, entity.LibraryLabelChange{
		FileIds:        designInt32sToInts(req.GetFileIds()),
		FolderIds:      designInt32sToInts(req.GetFolderIds()),
		SetColor:       req.GetSetColor(),
		Color:          req.GetColor(),
		AddTopicIds:    designInt32sToInts(req.GetAddTopicIds()),
		NewTopics:      newTopics,
		RemoveTopicIds: designInt32sToInts(req.GetRemoveTopicIds()),
	})
	if err != nil {
		return nil, libraryLabelFail(ctx, err)
	}
	out := &pb_admin.LabelLibraryItemsResponse{NewTopicIds: make([]int32, 0, len(ids))}
	for _, id := range ids {
		out.NewTopicIds = append(out.NewTopicIds, int32(id))
	}
	return out, nil
}

// libraryLabelFail maps the store's refusals to the contract's InvalidArgument words.
func libraryLabelFail(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, entity.ErrLibraryLabelFileNotFound):
		return status.Error(codes.InvalidArgument, "file_not_found")
	case errors.Is(err, entity.ErrFolderNotFound):
		return status.Error(codes.InvalidArgument, "folder_not_found")
	case errors.Is(err, entity.ErrFolderTopicNotFound):
		return status.Error(codes.InvalidArgument, "topic_not_found")
	case errors.Is(err, entity.ErrFolderColorInvalid):
		return status.Error(codes.InvalidArgument, "bad_color")
	case errors.Is(err, entity.ErrLibraryLabelTopicConflict):
		return status.Error(codes.InvalidArgument, entity.ErrLibraryLabelTopicConflict.Error())
	case errors.Is(err, entity.ErrLibraryBatchTooLarge):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	slog.Default().ErrorContext(ctx, "can't label library items", slog.String("err", err.Error()))
	return status.Error(codes.Internal, "can't label items")
}
