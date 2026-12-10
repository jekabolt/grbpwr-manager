package admin

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// withLibraryURLs mints the short-lived presigned urls for one file. It is the
// single place where the inline-safety policy is applied: a type that is not
// inline-safe gets NO view url at all, only a download one, so that svg and html
// can never be rendered from the bucket origin.
//
// Failures to sign are logged and swallowed: a file whose url could not be minted
// still lists correctly (with an inert tile) instead of failing the whole page.
func (s *Server) withLibraryURLs(ctx context.Context, f *entity.LibraryFile, pb *pb_admin.LibraryFile) *pb_admin.LibraryFile {
	if pb == nil || s.bucket == nil {
		return pb
	}
	if f.IsPatternMirror() {
		return s.withPatternMirrorURLs(ctx, f, s.signPatternMirrors(ctx, []*entity.LibraryFile{f})[f.Id], pb)
	}
	if dto.IsInlineSafeContentType(f.ContentType) {
		url, expiresAt, err := s.bucket.PresignLibraryObject(ctx, f.ObjectKey, false, f.FileName)
		if err != nil {
			slog.Default().ErrorContext(ctx, "can't presign library object",
				slog.Int("id", f.Id), slog.String("err", err.Error()))
		} else {
			pb.Url = url
			pb.UrlsExpireAt = timestamppb.New(expiresAt)
		}
	}
	dl, expiresAt, err := s.bucket.PresignLibraryObject(ctx, f.ObjectKey, true, f.FileName)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't presign library object for download",
			slog.Int("id", f.Id), slog.String("err", err.Error()))
	} else {
		pb.DownloadUrl = dl
		if pb.UrlsExpireAt == nil {
			pb.UrlsExpireAt = timestamppb.New(expiresAt)
		}
	}
	s.withLibraryPreviewURL(ctx, f, pb)
	return pb
}

// withLibraryPreviewURL signs the file's preview image, when it has one.
func (s *Server) withLibraryPreviewURL(ctx context.Context, f *entity.LibraryFile, pb *pb_admin.LibraryFile) {
	if pb == nil || s.bucket == nil || !f.PreviewObjectKey.Valid || f.PreviewObjectKey.String == "" {
		return
	}
	prev, _, err := s.bucket.PresignLibraryObject(ctx, f.PreviewObjectKey.String, false, f.FileName)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't presign library preview",
			slog.Int("id", f.Id), slog.String("err", err.Error()))
		return
	}
	pb.PreviewUrl = prev
}

// fillPublicMediaIDs sets public_media_id on converted files (pbs[i] is files[i]): the media made from
// each file by the library twin rule, in one batched lookup. A caller who may not read media gets 0
// and costs no query.
func (s *Server) fillPublicMediaIDs(ctx context.Context, files []entity.LibraryFile, pbs []*pb_admin.LibraryFile) error {
	if len(files) == 0 || !libraryAccessOf(ctx).MediaRead {
		return nil
	}
	shas := make([]string, 0, len(files))
	for i := range files {
		shas = append(shas, files[i].Sha256)
	}
	twins, err := s.repo.Library().MediaTwinIDs(ctx, shas)
	if err != nil {
		return err
	}
	for i := range files {
		if i < len(pbs) && pbs[i] != nil {
			pbs[i].PublicMediaId = int32(twins[strings.ToLower(strings.TrimSpace(files[i].Sha256))])
		}
	}
	return nil
}

// libraryFilesToPb converts and signs a page of files.
// Pattern mirrors are signed in one batch for the whole page.
func (s *Server) libraryFilesToPb(ctx context.Context, files []entity.LibraryFile) []*pb_admin.LibraryFile {
	out := make([]*pb_admin.LibraryFile, 0, len(files))
	ptrs := make([]*entity.LibraryFile, 0, len(files))
	for i := range files {
		ptrs = append(ptrs, &files[i])
	}
	var mirrors map[int]*pb_common.TechCardSizePattern
	if s.bucket != nil {
		mirrors = s.signPatternMirrors(ctx, ptrs)
	}
	for i := range files {
		f := &files[i]
		pb := dto.ConvertEntityLibraryFileToPb(f)
		if f.IsPatternMirror() && s.bucket != nil {
			out = append(out, s.withPatternMirrorURLs(ctx, f, mirrors[f.Id], pb))
			continue
		}
		out = append(out, s.withLibraryURLs(ctx, f, pb))
	}
	return out
}

// GetLibraryFile returns one file with its topics and freshly minted urls.
func (s *Server) GetLibraryFile(ctx context.Context, req *pb_admin.GetLibraryFileRequest) (*pb_admin.GetLibraryFileResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "file id is required")
	}
	f, err := s.repo.Files().GetFileById(ctx, int(req.Id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		slog.Default().ErrorContext(ctx, "can't get library file", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	pb := s.withLibraryURLs(ctx, f, dto.ConvertEntityLibraryFileToPb(f))
	if err := s.fillPublicMediaIDs(ctx, []entity.LibraryFile{*f}, []*pb_admin.LibraryFile{pb}); err != nil {
		slog.Default().ErrorContext(ctx, "can't find library file media twin", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	return &pb_admin.GetLibraryFileResponse{File: pb}, nil
}

// GetLibraryFileContent returns the bytes of a library file for the preview on its card.
//
// The row comes through GetFileById, the very read of the card, so the store's visibility predicate
// decides here exactly as it decides there: a file the caller may not see is ErrNoRows before any key
// reaches the bucket, and hidden is indistinguishable from unknown. The key comes from that row only.
func (s *Server) GetLibraryFileContent(ctx context.Context, req *pb_admin.GetLibraryFileContentRequest) (*pb_admin.GetLibraryFileContentResponse, error) {
	if req.GetId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "file id is required")
	}
	f, err := s.repo.Files().GetFileById(ctx, int(req.GetId()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		slog.Default().ErrorContext(ctx, "can't get library file for content", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	resp := &pb_admin.GetLibraryFileContentResponse{
		Sha256:       f.Sha256,
		LastEditedBy: f.ContentUpdatedBy,
		LastEditedAt: nullTimeToPb(f.ContentUpdatedAt),
	}
	if f.SizeBytes > taskFileViewLimit {
		resp.TooLarge = true
		return resp, nil
	}
	content, err := s.readLibraryFileWithin(ctx, f, taskFileViewLimit)
	if err != nil {
		// The row can understate the object, so the bucket read has the last word on the ceiling.
		if errors.Is(err, bucket.ErrLibraryObjectTooLarge) {
			resp.TooLarge = true
			return resp, nil
		}
		slog.Default().ErrorContext(ctx, "can't read library file", slog.Int("file_id", f.Id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't read file")
	}
	resp.Content = content
	return resp, nil
}

// SaveLibraryFileContent replaces the bytes of an .xlsx or .csv from its library card. The row comes
// through GetFileById, the read of the card itself, so a file the caller may not see is NotFound
// before anything reaches the bucket. The write is the task panel's, see saveSheetContent.
func (s *Server) SaveLibraryFileContent(ctx context.Context, req *pb_admin.SaveLibraryFileContentRequest) (*pb_admin.SaveLibraryFileContentResponse, error) {
	if req.GetFileId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "file id is required")
	}
	f, err := s.repo.Files().GetFileById(ctx, int(req.GetFileId()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		slog.Default().ErrorContext(ctx, "can't get library file for save", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	res, err := s.saveSheetContent(ctx, f, req.GetContent(), req.GetBaseSha256(), req.GetForce(), slog.String("from", "library"))
	if err != nil {
		return nil, err
	}
	return &pb_admin.SaveLibraryFileContentResponse{
		Conflict:      res.Conflict,
		CurrentSha256: res.CurrentSha256,
		LastEditedBy:  res.LastEditedBy,
		LastEditedAt:  nullTimeToPb(res.LastEditedAt),
		SizeBytes:     res.SizeBytes,
	}, nil
}

// ListLibraryFiles is the grid.
func (s *Server) ListLibraryFiles(ctx context.Context, req *pb_admin.ListLibraryFilesRequest) (*pb_admin.ListLibraryFilesResponse, error) {
	topicIDs, err := dto.ConvertPbTopicFilterToEntity(req.TopicIds)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// Фильтр по человеку разбирается ОДНОЙ функцией вместе с ролью: id и роль — половины
	// одного контрола, и разбери их порознь, «роль без человека» и «человек без роли»
	// разъехались бы между вызывающими. Несуществующий id — пустая выдача, а не отказ (довод
	// про оракул существования аккаунтов — в самом конвертере).
	personID, personRole := dto.ConvertPbLibraryPersonFilterToEntity(req.PersonId, req.PersonRole)
	files, total, err := s.repo.Files().ListFiles(ctx, entity.LibraryFileListFilter{
		TopicId: int(req.TopicId),
		// Пересечение: файл обязан нести ВСЕ выбранные темы. Приоритет фильтров
		// (untopiced > topic_ids > topic_id) разрешается в сторе, чтобы правило
		// жило в одном месте и не разъехалось между вызывающими.
		TopicIds:   topicIDs,
		Untopiced:  req.Untopiced,
		Search:     req.Search,
		PersonId:   personID,
		PersonRole: personRole,
		// Проект и роль едут как есть: непригодные комбинации («без роли» без проекта, проект
		// или роль вместе с «разобрать») отвергает СТОР, одним местом на всех вызывающих. Здесь
		// их отсеивать нельзя — правило, размазанное по двум слоям, разъезжается на первой правке.
		ProjectTopicId: int(req.ProjectTopicId),
		RoleId:         int(req.RoleId),
		WithoutRole:    req.WithoutRole,
		Limit:          int(req.Limit),
		Offset:         int(req.Offset),
		SortBy:         dto.ConvertPbLibraryFileSortToEntity(req.SortBy),
		// A library is read newest-first, so an unspecified order must mean
		// descending. The shared converter maps UNKNOWN to ascending, which is right
		// for the lists it was written for and wrong here — so the default is chosen
		// at this call site rather than by changing what UNKNOWN means everywhere.
		OrderFactor: listOrderOrNewestFirst(req.OrderFactor),
	})
	if err != nil {
		// Предел — довод вызывающего, а не сбой сервера: под Internal он доезжал бы
		// как «не удалось», и упёршийся в него человек не узнал бы ни причины, ни
		// того, что делать дальше.
		if errors.Is(err, entity.ErrLibraryBatchTooLarge) || errors.Is(err, entity.ErrLibraryFilterInvalid) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		slog.Default().ErrorContext(ctx, "can't list library files", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list files")
	}
	pbs := s.libraryFilesToPb(ctx, files)
	if err := s.fillPublicMediaIDs(ctx, files, pbs); err != nil {
		slog.Default().ErrorContext(ctx, "can't find library file media twins", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list files")
	}
	return &pb_admin.ListLibraryFilesResponse{
		Files: pbs,
		Total: int32(total),
	}, nil
}

// UpdateLibraryFile renames a file and replaces its topic set.
func (s *Server) UpdateLibraryFile(ctx context.Context, req *pb_admin.UpdateLibraryFileRequest) (*pb_admin.UpdateLibraryFileResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "file id is required")
	}
	name, err := dto.ValidateLibraryFileName(req.FileName)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	topicIDs, newTopics, err := dto.ConvertPbTopicSelectionToEntity(req.TopicIds, req.NewTopics)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if err := s.repo.Files().UpdateFile(ctx, int(req.Id), name, topicIDs, newTopics); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "topic_id does not reference an existing topic")
		}
		slog.Default().ErrorContext(ctx, "can't update library file", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't update file")
	}
	return &pb_admin.UpdateLibraryFileResponse{}, nil
}

// DeleteLibraryFile removes the row and then, best-effort, the bytes.
//
// The order matters: the row goes first inside a transaction that also refuses
// while a task holds the file. Deleting the object first would risk a dangling
// row pointing at bytes that are gone — a file that lists but cannot open, which
// is worse than an orphaned object nobody sees.
func (s *Server) DeleteLibraryFile(ctx context.Context, req *pb_admin.DeleteLibraryFileRequest) (*pb_admin.DeleteLibraryFileResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "file id is required")
	}
	keys, err := s.repo.Files().DeleteFile(ctx, int(req.Id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		if errors.Is(err, entity.ErrLibraryFileInUse) || errors.Is(err, entity.ErrLibraryFileOnTechCard) {
			// FailedPrecondition, not InvalidArgument: the request was fine, the
			// world is not ready for it. The message names the holding cards.
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		slog.Default().ErrorContext(ctx, "can't delete library file", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete file")
	}
	if len(keys) > 0 {
		// The row is already gone; anything left in the bucket is now unreachable.
		// Detached context: the delete has already succeeded from the caller's point
		// of view, and cleanup must not depend on them still waiting.
		cleanupObjects(ctx, s.bucket, keys...)
	}
	return &pb_admin.DeleteLibraryFileResponse{}, nil
}

// ListFileTopics is the rail: topics by usage plus the two badges.
func (s *Server) ListFileTopics(ctx context.Context, req *pb_admin.ListFileTopicsRequest) (*pb_admin.ListFileTopicsResponse, error) {
	topics, untopiced, total, err := s.repo.Files().ListTopics(ctx, req.GetIncludeArchived())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list file topics", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list topics")
	}
	return &pb_admin.ListFileTopicsResponse{
		Topics:         dto.ConvertEntityFileTopicsWithCountToPb(topics),
		UntopicedCount: int32(untopiced),
		TotalFiles:     int32(total),
	}, nil
}

// CreateFileTopic creates a topic, or returns the existing one with that name.
func (s *Server) CreateFileTopic(ctx context.Context, req *pb_admin.CreateFileTopicRequest) (*pb_admin.CreateFileTopicResponse, error) {
	name, err := dto.ValidateLibraryTopicName(req.Name)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	id, err := s.repo.Files().CreateTopic(ctx, name, req.Description)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't create file topic", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't create topic")
	}
	return &pb_admin.CreateFileTopicResponse{Id: int32(id)}, nil
}

// RenameFileTopic updates a topic's name and description together.
func (s *Server) RenameFileTopic(ctx context.Context, req *pb_admin.RenameFileTopicRequest) (*pb_admin.RenameFileTopicResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "topic id is required")
	}
	name, err := dto.ValidateLibraryTopicName(req.Name)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if err := s.repo.Files().RenameTopic(ctx, int(req.Id), name, req.Description); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "topic not found")
		}
		if s.repo.IsErrUniqueViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "a topic with this name already exists")
		}
		slog.Default().ErrorContext(ctx, "can't rename file topic", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't rename topic")
	}
	return &pb_admin.RenameFileTopicResponse{}, nil
}

// DeleteFileTopic removes a topic, refused while files still carry it.
func (s *Server) DeleteFileTopic(ctx context.Context, req *pb_admin.DeleteFileTopicRequest) (*pb_admin.DeleteFileTopicResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "topic id is required")
	}
	res, err := s.repo.Files().DeleteTopic(ctx, int(req.Id))
	if err != nil {
		if errors.Is(err, entity.ErrFileTopicInUse) {
			return nil, status.Errorf(codes.FailedPrecondition, "%v", err)
		}
		// A file attached between the pre-check and the DELETE lands here as a raw
		// FK violation. Same situation, same answer — not a 500.
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.FailedPrecondition, "topic still has files")
		}
		slog.Default().ErrorContext(ctx, "can't delete file topic", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete topic")
	}
	// НИ СТИЛИ, НИ ЗАДАЧИ УДАЛЕНИЕ НЕ ЗАПРЕЩАЮТ, НО ОБЯЗАНЫ БЫТЬ НАЗВАНЫ (0321, 0322). Проект без
	// файлов, но с привязанными вещами и висящими карточками, удаляется штатно — счётчик на экране
	// тем показывает файлы и ни о том, ни о другом не знает, поэтому отказ был бы тупиком без
	// способа увидеть, во что упёрся. А молчание сделало бы «убрал пустую съёмку» и «у восьми вещей
	// пропал ответ, каким файлом их сделали» двумя событиями, между которыми месяц.
	//
	// Числа едут РАЗДЕЛЬНО: склеенные, они больше не разбираются, и «унесло 12» перестаёт отвечать
	// на «двенадцать чего».
	return &pb_admin.DeleteFileTopicResponse{
		UnlinkedStyles: int32(res.UnlinkedStyles),
		UnlinkedTasks:  int32(res.UnlinkedTasks),
	}, nil
}

// MergeFileTopics folds one topic into another and deletes the source.
func (s *Server) MergeFileTopics(ctx context.Context, req *pb_admin.MergeFileTopicsRequest) (*pb_admin.MergeFileTopicsResponse, error) {
	if req.SourceId <= 0 || req.TargetId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "source and target topic ids are required")
	}
	if req.SourceId == req.TargetId {
		// Не no-op: слияние необратимо, и ответ «готово» на бессмысленный запрос
		// убедил бы человека, что он сделал то, чего не делал.
		return nil, status.Error(codes.InvalidArgument, "a topic cannot be merged into itself")
	}
	moved, err := s.repo.Files().MergeTopics(ctx, int(req.SourceId), int(req.TargetId))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "topic not found")
		}
		// Слияние между типами — довод вызывающего, а не сбой: проект и обычный ярлык хранят
		// разное, и «что станет с ролями» не имеет хорошего ответа. Клиент, кроме того, не
		// предлагает разнотипных целей в пикере, так что сюда доезжает только сломанный диалог.
		if errors.Is(err, entity.ErrFileTopicKindMismatch) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		slog.Default().ErrorContext(ctx, "can't merge file topics", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't merge topics")
	}
	return &pb_admin.MergeFileTopicsResponse{MovedFiles: int32(moved)}, nil
}

// AssignLibraryFileTopics ADDS topics to a set of files; it never replaces a
// file's set (see the rpc comment — a bulk write has not seen what it would erase).
func (s *Server) AssignLibraryFileTopics(ctx context.Context, req *pb_admin.AssignLibraryFileTopicsRequest) (*pb_admin.AssignLibraryFileTopicsResponse, error) {
	if len(req.FileIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one file id is required")
	}
	fileIDs := make([]int, 0, len(req.FileIds))
	seen := make(map[int]bool, len(req.FileIds))
	for _, id := range req.FileIds {
		if id <= 0 {
			return nil, status.Error(codes.InvalidArgument, "file id must be positive")
		}
		if seen[int(id)] {
			continue
		}
		seen[int(id)] = true
		fileIDs = append(fileIDs, int(id))
	}
	topicIDs, newTopics, err := dto.ConvertPbTopicSelectionToEntity(req.TopicIds, req.NewTopics)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if len(topicIDs) == 0 && len(newTopics) == 0 {
		return nil, status.Error(codes.InvalidArgument, "at least one topic is required")
	}
	assigned, err := s.repo.Files().AssignTopics(ctx, fileIDs, topicIDs, newTopics)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "topic not found")
		}
		// Предел проверяется ПЕРЕД вопросом к драйверу: это наша собственная граница,
		// а не нарушение внешнего ключа, и спрашивать про неё MySQL бессмысленно.
		if errors.Is(err, entity.ErrLibraryBatchTooLarge) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "topic_id does not reference an existing topic")
		}
		slog.Default().ErrorContext(ctx, "can't assign library file topics", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't assign topics")
	}
	return &pb_admin.AssignLibraryFileTopicsResponse{Assigned: int32(assigned)}, nil
}

// listOrderOrNewestFirst resolves the list order, defaulting to newest-first.
func listOrderOrNewestFirst(f pb_common.OrderFactor) entity.OrderFactor {
	if f == pb_common.OrderFactor_ORDER_FACTOR_UNKNOWN {
		return entity.Descending
	}
	return dto.ConvertPBCommonOrderFactorToEntity(f)
}
