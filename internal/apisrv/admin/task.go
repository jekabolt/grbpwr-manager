package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	pb_common "github.com/jekabolt/grbpwr-manager/proto/gen/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// taskFKViolationMsg перечисляет ВСЕ поля карточки, у которых есть внешний ключ и которые поэтому
// могут доехать сюда как 1452. Перечень неполный хуже, чем никакого: человек шлёт мёртвый sample_id,
// читает список, не находит в нём своего поля и ищет ошибку не там. order_uuid здесь намеренно нет —
// у него внешнего ключа не было никогда (0090: «best-effort (no FK)»), и назвать его значило бы
// пообещать проверку, которой не существует.
const taskFKViolationMsg = "tech_card_id, product_id, archive_id, fitting_id, production_run_id, sample_id, project_topic_id, parent_task_id, media_id, or file_id does not reference an existing record"

// taskCommentAuthorMsg — то, что слышит человек, дотянувшийся до чужой реплики. НАЗЫВАЕТ правило
// целиком, включая исключение: «нет прав» без объяснения отправляет спрашивать в телеграм.
// Формулировка сужена относительно библиотечной (там «edit or delete») — правки реплики задачи в
// этой волне нет, и обещать её нельзя.
const taskCommentAuthorMsg = "you can delete only your own comment (a super admin — any)"

// mayEditTaskComment — ВТОРОЙ ГЕЙТ ленты задачи. ПОСТРОЧНАЯ КОПИЯ mayEditLibraryFileComment
// (files_comments.go), и первоисточник назван намеренно: два гейта не обобщены в один хелпер через
// интерфейс, потому что типы разные, а три строки логики дешевле преждевременной абстракции — но
// разойтись они не имеют права, и читатель обязан знать, с чем сверяться.
//
// ПОЧЕМУ tasks:write НЕДОСТАТОЧНО. Карта прав знает СЕКЦИЮ, но не знает, ЧЬЯ это реплика. «Стирай
// что угодно в обсуждении» — не право на раздел, это возможность убрать чужие слова задним числом.
//
// СРАВНЕНИЕ ПО СТРОКЕ author ПРИ ОБЯЗАТЕЛЬНОЙ ЖИВОЙ ССЫЛКЕ author_id. Одного совпадения имени мало:
// UNIQUE на admins.username освобождает имя при удалении аккаунта, и НОВЫЙ pasha совпал бы по имени
// со всей перепиской прежнего. Живая ссылка есть только у реплики, чей автор ВСЁ ЕЩЁ существует, а
// имя уникально — значит совпадение имени при живой ссылке — тот же самый человек. Цена: реплику
// уволенного не удалит никто, кроме супера, и это правильный ответ — автора, который мог бы
// согласиться, больше нет.
//
// Fails closed на контексте без авторизации: без клеймов человек не супер, а пустое имя не совпадает
// ни с одним автором.
func mayEditTaskComment(ctx context.Context, c *entity.TaskComment) bool {
	if c == nil {
		return false
	}
	if az, ok := authsrv.GetAdminAuthz(ctx); ok && az.FullAccess() {
		return true
	}
	caller := authsrv.GetAdminUsername(ctx)
	if caller == "" {
		return false
	}
	return c.AuthorId.Valid && c.Author == caller
}

// AddTask creates a new kanban task from its content + placement. created_by is
// stamped from the caller's JWT; the card is appended to its (board,status) column.
func (s *Server) AddTask(ctx context.Context, req *pb_admin.AddTaskRequest) (*pb_admin.AddTaskResponse, error) {
	ti, err := dto.ConvertPbTaskInsertToEntity(req.Task)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// board_id wins; the legacy enum is accepted for clients built before board ids.
	board, err := dto.ConvertPbTaskBoardRefToEntity(req.BoardId, req.Board)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if board.IsZero() {
		return nil, status.Error(codes.InvalidArgument, "task board is required")
	}
	// The initial column defaults to TODO when unset.
	taskStatus := entity.TaskStatusTodo
	if req.Status != pb_common.TaskStatus_TASK_STATUS_UNKNOWN {
		st, err := dto.ConvertPbTaskStatusToEntity(req.Status)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		taskStatus = st
	}

	// Родитель принимается ТОЛЬКО при создании (см. довод в admin.proto). Отрицательный id — тот же
	// отказ по знаку, что у восьми глубоких ссылок; несуществующий доедет внешним ключом.
	if req.ParentTaskId < 0 {
		return nil, status.Error(codes.InvalidArgument, "parent_task_id must not be negative")
	}
	t := &entity.Task{
		TaskInsert: *ti,
		BoardRef:   board,
		Status:     taskStatus,
		CreatedBy:  authsrv.GetAdminUsername(ctx),
	}
	if req.ParentTaskId > 0 {
		t.ParentTaskId = sql.NullInt32{Int32: req.ParentTaskId, Valid: true}
	}
	id, err := s.repo.Tasks().AddTask(ctx, t)
	if err != nil {
		// ССЫЛКА НА ТЕМУ, КОТОРАЯ НЕ ПРОЕКТ (0322), ОТВЕЧАЕТ ФРАЗОЙ, А НЕ КОДОМ КЛЮЧА. Внешний
		// ключ здесь и не срабатывает — тема существует, она просто ярлык, — а сообщение про
		// «does not reference an existing record» было бы прямым враньём: id существует.
		if errors.Is(err, entity.ErrTaskNeedsProjectTopic) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if errors.Is(err, entity.ErrTaskBoardNotFound) {
			return nil, status.Error(codes.InvalidArgument, "task board does not exist")
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, taskFKViolationMsg)
		}
		slog.Default().ErrorContext(ctx, "can't add task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't add task")
	}
	s.fileTechCards(ctx, entity.TechCardFilingRef{TaskId: id})
	return &pb_admin.AddTaskResponse{Id: int32(id)}, nil
}

// GetTask returns a task by id.
// GetTaskIdByTicker resolves a task link (/tasks/LEK-67), old board keys from before a rename too.
func (s *Server) GetTaskIdByTicker(ctx context.Context, req *pb_admin.GetTaskIdByTickerRequest) (*pb_admin.GetTaskIdByTickerResponse, error) {
	if strings.TrimSpace(req.Ticker) == "" {
		return nil, status.Error(codes.InvalidArgument, "ticker is required")
	}
	id, err := s.repo.Tasks().GetTaskIdByTicker(ctx, req.Ticker)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		slog.Default().ErrorContext(ctx, "can't get task by ticker", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't get task")
	}
	return &pb_admin.GetTaskIdByTickerResponse{Id: int32(id)}, nil
}

func (s *Server) GetTask(ctx context.Context, req *pb_admin.GetTaskRequest) (*pb_admin.GetTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	t, err := s.repo.Tasks().GetTaskById(ctx, int(req.Id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		slog.Default().ErrorContext(ctx, "can't get task by id", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't get task")
	}
	// Library attachments are resolved here rather than in the task store, so the
	// task store never has to know the files store — and because the resolved form
	// carries presigned urls, which only make sense for the life of one response.
	//
	// Deliberately gated on tasks:read, not files:read: an attachment is part of
	// the card's content, exactly as its media already is. The files section gates
	// the library itself, not what someone chose to pin to a task.
	var files []*pb_admin.LibraryFile
	if len(t.FileIds) > 0 {
		resolved, err := s.repo.Files().ListFilesByIds(ctx, t.FileIds)
		if err != nil {
			// A card that cannot resolve its attachments is still a card worth
			// showing; losing the whole task over a file lookup would be worse.
			slog.Default().ErrorContext(ctx, "can't resolve task files",
				slog.Int("task_id", t.Id), slog.String("err", err.Error()))
		} else {
			files = s.libraryFilesToPb(ctx, resolved)
		}
	}
	// Folders resolve the same way and under the same gate as files: part of the card's content.
	// A folder that cannot be read is left out rather than failing the card.
	folders := make([]*pb_admin.LibraryFolder, 0, len(t.FolderIds))
	for _, id := range t.FolderIds {
		f, err := s.repo.Library().GetFolder(ctx, id)
		if err != nil {
			if !errors.Is(err, entity.ErrFolderNotFound) {
				slog.Default().ErrorContext(ctx, "can't resolve task folder",
					slog.Int("task_id", t.Id), slog.Int("folder_id", id), slog.String("err", err.Error()))
			}
			continue
		}
		folders = append(folders, libraryFolderToPb(*f))
	}
	return &pb_admin.GetTaskResponse{
		Task:          dto.ConvertEntityTaskToPb(t),
		Files:         files,
		StatusHistory: dto.ConvertEntityTaskStatusHistoryToPb(t.StatusHistory),
		Folders:       folders,
	}, nil
}

// taskFileViewLimit is the viewing ceiling for a library file, on a task and on its own card: the
// bytes sit in memory and then travel as base64 inside JSON. A bigger file is downloaded through its
// presigned url.
const taskFileViewLimit = 10 * 1024 * 1024

// GetTaskFileContent returns the bytes of a file attached to a task.
//
// tasks:read alone must not open the library, so the file has to be attached to THIS task. The row
// comes through ListFilesByIds, which applies the same visibility as the attachment list in GetTask:
// a restricted file is NotFound here exactly as it is absent there. The key comes from that row only.
func (s *Server) GetTaskFileContent(ctx context.Context, req *pb_admin.GetTaskFileContentRequest) (*pb_admin.GetTaskFileContentResponse, error) {
	f, err := s.attachedTaskFile(ctx, req.GetTaskId(), req.GetFileId())
	if err != nil {
		return nil, err
	}
	resp := &pb_admin.GetTaskFileContentResponse{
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
		slog.Default().ErrorContext(ctx, "can't read task file", slog.Int("file_id", f.Id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't read file")
	}
	resp.Content = content
	return resp, nil
}

// attachedTaskFile resolves a file through a task: the task exists, the file is attached to it, and
// the caller may see it. All three failures answer the same NotFound, so a task id cannot be used to
// find out that a file exists. The read and the save share this, so they can never disagree.
func (s *Server) attachedTaskFile(ctx context.Context, taskID, fileID int32) (*entity.LibraryFile, error) {
	if taskID <= 0 || fileID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id and file id are required")
	}
	t, err := s.repo.Tasks().GetTaskById(ctx, int(taskID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		slog.Default().ErrorContext(ctx, "can't get task for file content", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	id := int(fileID)
	if !slices.Contains(t.FileIds, id) {
		return nil, status.Error(codes.NotFound, "file not found")
	}
	files, err := s.repo.Files().ListFilesByIds(ctx, []int{id})
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't resolve task file", slog.Int("file_id", id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get file")
	}
	if len(files) == 0 {
		return nil, status.Error(codes.NotFound, "file not found")
	}
	return &files[0], nil
}

// SaveTaskFileContent replaces the bytes of a sheet attached to a task, under a compare-and-set on
// sha256. It changes the library file itself: other tasks with this file and the library see the new
// bytes at once, and no old version is kept.
//
// The order is the note editor's: bytes into the bucket, then the row, and only after that the old
// objects go. A failed upload never touches the row, and an orphaned object costs far less than a row
// that points at nothing.
func (s *Server) SaveTaskFileContent(ctx context.Context, req *pb_admin.SaveTaskFileContentRequest) (*pb_admin.SaveTaskFileContentResponse, error) {
	f, err := s.attachedTaskFile(ctx, req.GetTaskId(), req.GetFileId())
	if err != nil {
		return nil, err
	}
	res, err := s.saveSheetContent(ctx, f, req.GetContent(), req.GetBaseSha256(), req.GetForce(), slog.Int("task_id", int(req.GetTaskId())))
	if err != nil {
		return nil, err
	}
	return &pb_admin.SaveTaskFileContentResponse{
		Conflict:      res.Conflict,
		CurrentSha256: res.CurrentSha256,
		LastEditedBy:  res.LastEditedBy,
		LastEditedAt:  nullTimeToPb(res.LastEditedAt),
		SizeBytes:     res.SizeBytes,
	}, nil
}

// saveSheetContent is the one write of a sheet's bytes, shared by the task panel and the library
// card: they differ only in how the row is resolved and which section gates the call.
//
// The order is the note editor's: bytes into the bucket, then the row, and only after that the old
// objects go. A failed upload never touches the row, and an orphaned object costs far less than a row
// that points at nothing.
func (s *Server) saveSheetContent(ctx context.Context, f *entity.LibraryFile, content []byte, baseSha256 string, force bool, where slog.Attr) (*entity.LibraryFileContentSaveResult, error) {
	if f.IsPatternMirror() {
		// The bytes are the tech card's pattern version: never rewritten, never deleted from here.
		return nil, status.Error(codes.FailedPrecondition, "pattern files can't be edited")
	}
	ext := strings.ToLower(filepath.Ext(f.FileName))
	if ext != taskSheetXLSX && ext != taskSheetCSV {
		return nil, status.Error(codes.FailedPrecondition, "only .xlsx and .csv files can be edited")
	}
	if err := validateTaskSheetBytes(ext, content); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	username := authsrv.GetAdminUsername(ctx)

	objectKey, sha256hex, size, err := s.bucket.UploadLibraryObject(ctx, bytes.NewReader(content), f.ContentType, strings.TrimPrefix(ext, "."))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't store sheet object",
			slog.String("username", username), slog.Int("file_id", f.Id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "could not store the file")
	}

	res, err := s.repo.Files().SaveFileContent(ctx, entity.LibraryFileContentSave{
		FileId:     f.Id,
		BaseSha256: baseSha256,
		Force:      force,
		ObjectKey:  objectKey,
		Sha256:     sha256hex,
		SizeBytes:  size,
		EditedBy:   username,
	})
	if err != nil {
		cleanupObjects(ctx, s.bucket, objectKey)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "file not found")
		}
		slog.Default().ErrorContext(ctx, "can't save sheet content",
			slog.String("username", username), slog.Int("file_id", f.Id), slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "could not save the file")
	}

	if res.Conflict {
		// Nothing was written, so the object just uploaded belongs to nobody.
		cleanupObjects(ctx, s.bucket, objectKey)
		slog.Default().InfoContext(ctx, "sheet save conflicted",
			slog.String("username", username), slog.Int("file_id", f.Id), where,
			slog.String("last_edited_by", res.LastEditedBy))
		return res, nil
	}

	// The row comes before the bytes: removing the old object first would leave a failed write
	// pointing at nothing.
	var previous []string
	if res.PreviousObjectKey != "" {
		previous = append(previous, res.PreviousObjectKey)
	}
	if res.PreviousPreviewKey != "" {
		previous = append(previous, res.PreviousPreviewKey)
	}
	if len(previous) > 0 {
		cleanupObjects(ctx, s.bucket, previous...)
	}
	slog.Default().InfoContext(ctx, "sheet saved",
		slog.String("username", username), slog.Int("file_id", f.Id), where,
		slog.Int64("size_bytes", size), slog.Bool("forced", force))
	return res, nil
}

const (
	taskSheetXLSX = ".xlsx"
	taskSheetCSV  = ".csv"
	// xlsxWorkbookPart is the one part every workbook has. A zip without it is not a workbook.
	xlsxWorkbookPart = "xl/workbook.xml"
)

// validateTaskSheetBytes refuses what must never replace a plan: nothing, more than the ceiling (the
// read could not return it), and bytes that are not a workbook under an .xlsx name.
func validateTaskSheetBytes(ext string, content []byte) error {
	if len(content) == 0 {
		return errors.New("content is required")
	}
	if len(content) > taskFileViewLimit {
		return fmt.Errorf("content is over the %d byte limit", taskFileViewLimit)
	}
	if ext != taskSheetXLSX {
		return nil
	}
	zr, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		return errors.New("content is not an xlsx workbook")
	}
	for _, part := range zr.File {
		if part.Name == xlsxWorkbookPart {
			return nil
		}
	}
	return errors.New("content is not an xlsx workbook")
}

func nullTimeToPb(t sql.NullTime) *timestamppb.Timestamp {
	if !t.Valid {
		return nil
	}
	return timestamppb.New(t.Time)
}

// UpdateTask replaces a task's content. Placement is not touched here (see MoveTask).
func (s *Server) UpdateTask(ctx context.Context, req *pb_admin.UpdateTaskRequest) (*pb_admin.UpdateTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	ti, err := dto.ConvertPbTaskInsertToEntity(req.Task)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	ti.DescriptionRestore = req.DescriptionRestore
	// The description before the save: only people newly @-mentioned get a mention (0505), so the
	// autosave rewriting the same text every second mentions nobody twice. Unreadable = no mentions.
	oldDesc, oldDescErr := s.repo.Tasks().TaskDescription(ctx, int(req.Id))
	if err := s.repo.Tasks().UpdateTask(ctx, int(req.Id), ti, authsrv.GetAdminUsername(ctx)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		// Проверяется ПОСЛЕ ErrNoRows и до внешнего ключа — см. довод в AddTask. Порядок здесь
		// несущий: «задачи нет» и «тема не проект» — разные ответы на разные ошибки человека.
		if errors.Is(err, entity.ErrTaskNeedsProjectTopic) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, taskFKViolationMsg)
		}
		slog.Default().ErrorContext(ctx, "can't update task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't update task")
	}
	s.fileTechCards(ctx, entity.TechCardFilingRef{TaskId: int(req.Id)})
	if oldDescErr == nil && ti.Description.String != oldDesc {
		s.recordMentions(ctx, int(req.Id), 0, authsrv.GetAdminUsername(ctx), ti.Description.String, oldDesc)
	}
	return &pb_admin.UpdateTaskResponse{}, nil
}

// MoveTask changes a task's placement (board/column/position), the drag-and-drop
// endpoint. An unset board keeps the current one; the target column is required.
func (s *Server) MoveTask(ctx context.Context, req *pb_admin.MoveTaskRequest) (*pb_admin.MoveTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	// Board is optional: board_id wins, else the legacy enum; both unset = keep the current board.
	board, err := dto.ConvertPbTaskBoardRefToEntity(req.BoardId, req.Board)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	taskStatus, err := dto.ConvertPbTaskStatusToEntity(req.Status)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "target status is required")
	}
	if err := s.repo.Tasks().MoveTask(ctx, int(req.Id), board, taskStatus, int(req.Position), authsrv.GetAdminUsername(ctx)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		if errors.Is(err, entity.ErrTaskBoardNotFound) {
			return nil, status.Error(codes.InvalidArgument, "target board does not exist")
		}
		slog.Default().ErrorContext(ctx, "can't move task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't move task")
	}
	return &pb_admin.MoveTaskResponse{}, nil
}

// DeleteTask deletes a task by id (labels, media, comments cascade).
func (s *Server) DeleteTask(ctx context.Context, req *pb_admin.DeleteTaskRequest) (*pb_admin.DeleteTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	if err := s.repo.Tasks().DeleteTask(ctx, int(req.Id)); err != nil {
		slog.Default().ErrorContext(ctx, "can't delete task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't delete task")
	}
	return &pb_admin.DeleteTaskResponse{}, nil
}

// AddTaskComment appends a comment to a task. author is stamped from the JWT.
func (s *Server) AddTaskComment(ctx context.Context, req *pb_admin.AddTaskCommentRequest) (*pb_admin.AddTaskCommentResponse, error) {
	ci, err := dto.ConvertPbTaskCommentInsertToEntity(req.Comment)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	author := authsrv.GetAdminUsername(ctx)
	if author == "" {
		// Реплика без автора не принадлежит никому: её не смог бы удалить даже написавший, потому
		// что «только свою» ей не с чем сопоставить. Лучше отказать сразу, чем положить в ленту
		// неудаляемую строку. Тот же отказ и та же фраза, что у AddLibraryFileComment.
		return nil, status.Error(codes.PermissionDenied, "comment author is unknown")
	}
	if s.reviewEnabled(ctx) && strings.HasPrefix(strings.TrimSpace(ci.Body), "/qa ") {
		return s.reviewReply(ctx, ci, author)
	}
	id, err := s.repo.Tasks().AddTaskComment(ctx, ci, author)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "task_id does not reference an existing task")
		}
		slog.Default().ErrorContext(ctx, "can't add task comment", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't add task comment")
	}
	s.recordMentions(ctx, ci.TaskId, id, author, ci.Body, "")
	return &pb_admin.AddTaskCommentResponse{Id: int32(id)}, nil
}

// ListTaskComments returns a task's comments, oldest first.
func (s *Server) ListTaskComments(ctx context.Context, req *pb_admin.ListTaskCommentsRequest) (*pb_admin.ListTaskCommentsResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	comments, err := s.repo.Tasks().ListTaskComments(ctx, int(req.TaskId))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list task comments", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't list task comments")
	}
	pbComments := make([]*pb_common.TaskComment, 0, len(comments))
	for i := range comments {
		pbComments = append(pbComments, dto.ConvertEntityTaskCommentToPb(&comments[i]))
	}
	return &pb_admin.ListTaskCommentsResponse{Comments: pbComments}, nil
}

// ListTaskDescriptionVersions returns a task's description history, newest first (0504).
func (s *Server) ListTaskDescriptionVersions(ctx context.Context, req *pb_admin.ListTaskDescriptionVersionsRequest) (*pb_admin.ListTaskDescriptionVersionsResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	versions, err := s.repo.Tasks().ListTaskDescriptionVersions(ctx, int(req.TaskId))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list task description versions", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list task description versions")
	}
	pbVersions := make([]*pb_admin.TaskDescriptionVersion, 0, len(versions))
	for i := range versions {
		pbVersions = append(pbVersions, dto.ConvertEntityTaskDescriptionVersionToPb(&versions[i]))
	}
	return &pb_admin.ListTaskDescriptionVersionsResponse{Versions: pbVersions}, nil
}

// GetTaskDescriptionVersion returns one description version; NotFound when it is not the task's.
func (s *Server) GetTaskDescriptionVersion(ctx context.Context, req *pb_admin.GetTaskDescriptionVersionRequest) (*pb_admin.GetTaskDescriptionVersionResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	if req.VersionId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "version_id is required")
	}
	v, err := s.repo.Tasks().GetTaskDescriptionVersion(ctx, int(req.TaskId), int(req.VersionId))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "description version not found")
		}
		slog.Default().ErrorContext(ctx, "can't get task description version", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't get task description version")
	}
	return &pb_admin.GetTaskDescriptionVersionResponse{Version: dto.ConvertEntityTaskDescriptionVersionToPb(v)}, nil
}

// ListTasks lists tasks with optional placement and linked-entity filters.
func (s *Server) ListTasks(ctx context.Context, req *pb_admin.ListTasksRequest) (*pb_admin.ListTasksResponse, error) {
	filter := entity.TaskListFilter{
		Assignee:        req.Assignee,
		TechCardId:      int(req.TechCardId),
		ProductId:       int(req.ProductId),
		OrderUuid:       req.OrderUuid,
		ArchiveId:       int(req.ArchiveId),
		FittingId:       int(req.FittingId),
		ProductionRunId: int(req.ProductionRunId),
		SampleId:        int(req.SampleId),
		// ЗАДАЧИ ПРОЕКТА ИДУТ ПОД ПРАВАМИ ЗАДАЧ (0322). Здесь для этого не сделано НИЧЕГО, и это
		// главное свойство решения: фильтр живёт на уже существующем ListTasks, у которого в
		// rbac.go стоит rd(tasks). Отдельный RPC пришлось бы классифицировать заново, и там
		// проект однажды стал бы боковым каналом к задачам, которых человек иначе не видит.
		ProjectTopicId: int(req.ProjectTopicId),
		// «Сабтаски этой задачи» — фильтр того же списка под тем же rd(tasks), по тому же доводу о
		// правах, что и project_topic_id выше.
		ParentTaskId:    int(req.ParentTaskId),
		IncludeArchived: req.IncludeArchived,
		Query:           req.Query,
		Limit:           int(req.Limit),
		Offset:          int(req.Offset),
		OrderFactor:     dto.ConvertPBCommonOrderFactorToEntity(req.OrderFactor),
	}
	if req.ClosedFrom != nil {
		if err := req.ClosedFrom.CheckValid(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid closed_from: %v", err)
		}
		filter.ClosedFrom = sql.NullTime{Time: req.ClosedFrom.AsTime(), Valid: true}
	}
	if req.ClosedTo != nil {
		if err := req.ClosedTo.CheckValid(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid closed_to: %v", err)
		}
		filter.ClosedTo = sql.NullTime{Time: req.ClosedTo.AsTime(), Valid: true}
	}
	if filter.ClosedFrom.Valid && filter.ClosedTo.Valid && !filter.ClosedFrom.Time.Before(filter.ClosedTo.Time) {
		return nil, status.Error(codes.InvalidArgument, "closed_from must be before closed_to")
	}
	// The board's historical position order remains unchanged. A closing-period query, however,
	// is a reverse chronology by default; callers can still explicitly request ascending order.
	if (filter.ClosedFrom.Valid || filter.ClosedTo.Valid) && req.OrderFactor == pb_common.OrderFactor_ORDER_FACTOR_UNKNOWN {
		filter.OrderFactor = entity.Descending
	}
	// board_id wins; the legacy enum filters by its seeded board.
	boardRef, err := dto.ConvertPbTaskBoardRefToEntity(req.BoardId, req.Board)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	filter.BoardId = boardRef.Id
	filter.Board = boardRef.Slug
	if req.Status != pb_common.TaskStatus_TASK_STATUS_UNKNOWN {
		st, err := dto.ConvertPbTaskStatusToEntity(req.Status)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		filter.Status = st
	}

	taskStore := s.repo.Tasks()
	tasks, total, err := taskStore.ListTasks(ctx, filter)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list tasks", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't list tasks")
	}
	pbTasks := make([]*pb_common.Task, 0, len(tasks))
	matches := make([]*pb_common.TaskMatch, 0, len(tasks))
	for i := range tasks {
		pbTasks = append(pbTasks, dto.ConvertEntityTaskToPb(&tasks[i]))
		if tasks[i].Match != nil {
			matches = append(matches, dto.ConvertEntityTaskMatchToPb(tasks[i].Match))
		}
	}

	// Closing facts stay off common.Task because that message is persisted in snapshots. Resolve
	// them once for all DONE rows on this page and return the parallel list-only projection.
	taskIDs := make([]int, 0, len(tasks))
	doneIDs := make([]int, 0, len(tasks))
	for i := range tasks {
		taskIDs = append(taskIDs, tasks[i].Id)
		if tasks[i].Status == entity.TaskStatusDone {
			doneIDs = append(doneIDs, tasks[i].Id)
		}
	}
	closed := make([]*pb_common.TaskClosed, 0, len(doneIDs))
	if len(doneIDs) > 0 {
		closedByID, err := taskStore.GetTaskClosedByIds(ctx, doneIDs)
		if err != nil {
			slog.Default().ErrorContext(ctx, "can't load task closing metadata", slog.String("err", err.Error()))
			return nil, status.Error(codes.Internal, "can't list tasks")
		}
		for _, taskID := range doneIDs {
			row, ok := closedByID[taskID]
			if !ok {
				slog.Default().ErrorContext(ctx, "DONE task has no closing history",
					slog.Int("task_id", taskID))
				return nil, status.Error(codes.Internal, "can't list tasks")
			}
			closed = append(closed, dto.ConvertEntityTaskClosedToPb(&row))
		}
	}

	// Status age is parallel list-only metadata for every returned task. One batched store query
	// selects the latest transition into each card's current status and applies legacy fallbacks.
	timing := make([]*pb_common.TaskTiming, 0, len(taskIDs))
	if len(taskIDs) > 0 {
		timingByID, err := taskStore.GetTaskTimingByIds(ctx, taskIDs)
		if err != nil {
			slog.Default().ErrorContext(ctx, "can't load task timing metadata", slog.String("err", err.Error()))
			return nil, status.Error(codes.Internal, "can't list tasks")
		}
		for _, taskID := range taskIDs {
			row, ok := timingByID[taskID]
			if !ok {
				slog.Default().ErrorContext(ctx, "task has no timing metadata",
					slog.Int("task_id", taskID))
				return nil, status.Error(codes.Internal, "can't list tasks")
			}
			timing = append(timing, dto.ConvertEntityTaskTimingToPb(&row))
		}
	}
	return &pb_admin.ListTasksResponse{
		Tasks: pbTasks, Total: int32(total), Closed: closed, Timing: timing, Matches: matches,
		CoverFiles: s.taskCoverFiles(ctx, tasks),
	}, nil
}

// coverContentTypes are the library pictures a browser draws inline; svg is left out on purpose
// (no inline url, see LibraryFile.url) and so is anything merely labelled image/ like dxf.
var coverContentTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/webp": true, "image/gif": true, "image/avif": true,
}

// taskCoverFiles picks, for every task on the page that has no media, its first attached library
// picture — the board card's cover. A picture pasted into the attach window lands in the private
// library, not in media, and the card used to read media only. One lookup for the whole page; a
// failed lookup costs the covers, never the list.
func (s *Server) taskCoverFiles(ctx context.Context, tasks []entity.Task) map[int32]*pb_admin.LibraryFile {
	var ids []int
	seen := map[int]bool{}
	for i := range tasks {
		if len(tasks[i].Media) > 0 {
			continue
		}
		for _, id := range tasks[i].FileIds {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	files, err := s.repo.Files().ListFilesByIds(ctx, ids)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't resolve task cover files", slog.String("err", err.Error()))
		return nil
	}
	byID := make(map[int]entity.LibraryFile, len(files))
	for _, f := range files {
		if coverContentTypes[strings.ToLower(f.ContentType)] {
			byID[f.Id] = f
		}
	}
	var picked []entity.LibraryFile
	owner := make([]int32, 0)
	for i := range tasks {
		if len(tasks[i].Media) > 0 {
			continue
		}
		for _, id := range tasks[i].FileIds {
			if f, ok := byID[id]; ok {
				picked = append(picked, f)
				owner = append(owner, int32(tasks[i].Id))
				break
			}
		}
	}
	if len(picked) == 0 {
		return nil
	}
	out := make(map[int32]*pb_admin.LibraryFile, len(picked))
	for i, pb := range s.libraryFilesToPb(ctx, picked) {
		if pb.GetPreviewUrl() == "" && pb.GetUrl() == "" {
			continue
		}
		out[owner[i]] = pb
	}
	return out
}

// ArchiveTask soft-archives a task (hidden from the board, restorable).
func (s *Server) ArchiveTask(ctx context.Context, req *pb_admin.ArchiveTaskRequest) (*pb_admin.ArchiveTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	if err := s.repo.Tasks().ArchiveTask(ctx, int(req.Id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found or already archived")
		}
		slog.Default().ErrorContext(ctx, "can't archive task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't archive task")
	}
	return &pb_admin.ArchiveTaskResponse{}, nil
}

// UnarchiveTask restores an archived task to the end of its column.
func (s *Server) UnarchiveTask(ctx context.Context, req *pb_admin.UnarchiveTaskRequest) (*pb_admin.UnarchiveTaskResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	if err := s.repo.Tasks().UnarchiveTask(ctx, int(req.Id)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found or not archived")
		}
		slog.Default().ErrorContext(ctx, "can't unarchive task", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't unarchive task")
	}
	return &pb_admin.UnarchiveTaskResponse{}, nil
}

// AddTaskChecklistItem appends a checklist item (subtask) to a task.
func (s *Server) AddTaskChecklistItem(ctx context.Context, req *pb_admin.AddTaskChecklistItemRequest) (*pb_admin.AddTaskChecklistItemResponse, error) {
	if req.TaskId <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task_id is required")
	}
	content, err := dto.ValidateChecklistContent(req.Content)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	id, err := s.repo.Tasks().AddTaskChecklistItem(ctx, int(req.TaskId), content)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "task not found")
		}
		slog.Default().ErrorContext(ctx, "can't add task checklist item", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't add task checklist item")
	}
	return &pb_admin.AddTaskChecklistItemResponse{Id: int32(id)}, nil
}

// SetTaskChecklistItemDone sets a checklist item's done flag.
func (s *Server) SetTaskChecklistItemDone(ctx context.Context, req *pb_admin.SetTaskChecklistItemDoneRequest) (*pb_admin.SetTaskChecklistItemDoneResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "checklist item id is required")
	}
	if err := s.repo.Tasks().SetTaskChecklistItemDone(ctx, int(req.Id), req.IsDone); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Errorf(codes.NotFound, "checklist item not found")
		}
		slog.Default().ErrorContext(ctx, "can't set task checklist item done", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't set task checklist item done")
	}
	return &pb_admin.SetTaskChecklistItemDoneResponse{}, nil
}

// DeleteTaskChecklistItem removes a checklist item.
func (s *Server) DeleteTaskChecklistItem(ctx context.Context, req *pb_admin.DeleteTaskChecklistItemRequest) (*pb_admin.DeleteTaskChecklistItemResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "checklist item id is required")
	}
	if err := s.repo.Tasks().DeleteTaskChecklistItem(ctx, int(req.Id)); err != nil {
		slog.Default().ErrorContext(ctx, "can't delete task checklist item", slog.String("err", err.Error()))
		return nil, status.Errorf(codes.Internal, "can't delete task checklist item")
	}
	return &pb_admin.DeleteTaskChecklistItemResponse{}, nil
}

// SetTaskFolders replaces the library folders attached to a task.
func (s *Server) SetTaskFolders(ctx context.Context, req *pb_admin.SetTaskFoldersRequest) (*pb_admin.SetTaskFoldersResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	ids := make([]int, 0, len(req.FolderIds))
	for _, id := range req.FolderIds {
		if id <= 0 {
			return nil, status.Error(codes.InvalidArgument, "folder_id must be positive")
		}
		ids = append(ids, int(id))
	}
	if err := s.repo.Tasks().SetTaskFolders(ctx, int(req.Id), ids); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "task not found")
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "folder_id does not reference an existing folder")
		}
		slog.Default().ErrorContext(ctx, "can't set task folders", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't set task folders")
	}
	return &pb_admin.SetTaskFoldersResponse{}, nil
}

// SetTaskParent делает задачу сабтаской другой; parent_task_id = 0 снимает родителя.
func (s *Server) SetTaskParent(ctx context.Context, req *pb_admin.SetTaskParentRequest) (*pb_admin.SetTaskParentResponse, error) {
	if req.Id <= 0 {
		return nil, status.Error(codes.InvalidArgument, "task id is required")
	}
	if req.ParentTaskId < 0 {
		return nil, status.Error(codes.InvalidArgument, "parent_task_id must not be negative")
	}
	if err := s.repo.Tasks().SetTaskParent(ctx, int(req.Id), int(req.ParentTaskId), authsrv.GetAdminUsername(ctx)); err != nil {
		// ПОРЯДОК НЕСУЩИЙ, как в UpdateTask: «задачи нет» и «так связывать нельзя» — разные ответы на
		// разные ошибки человека, а внешний ключ проверяется последним, потому что он отвечает за
		// третий случай — несуществующего РОДИТЕЛЯ.
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "task not found")
		}
		if errors.Is(err, entity.ErrTaskParentCycle) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "parent_task_id does not reference an existing task")
		}
		slog.Default().ErrorContext(ctx, "can't set task parent", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't set task parent")
	}
	return &pb_admin.SetTaskParentResponse{}, nil
}

// AddTaskLink связывает две задачи. Идемпотентно: существующая связь — успех, а не 1062.
func (s *Server) AddTaskLink(ctx context.Context, req *pb_admin.AddTaskLinkRequest) (*pb_admin.AddTaskLinkResponse, error) {
	from, to, kind, err := taskLinkEnds(req.TaskId, req.OtherTaskId, req.Kind)
	if err != nil {
		return nil, err
	}
	if err := s.repo.Tasks().AddTaskLink(ctx, from, to, kind, authsrv.GetAdminUsername(ctx)); err != nil {
		if errors.Is(err, entity.ErrTaskReverseBlock) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if s.repo.IsErrForeignKeyViolation(err) {
			return nil, status.Error(codes.InvalidArgument, "task_id or other_task_id does not reference an existing task")
		}
		slog.Default().ErrorContext(ctx, "can't add task link", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't add task link")
	}
	return &pb_admin.AddTaskLinkResponse{}, nil
}

// DeleteTaskLink снимает связь с любой из двух сторон. Идемпотентно и молча.
func (s *Server) DeleteTaskLink(ctx context.Context, req *pb_admin.DeleteTaskLinkRequest) (*pb_admin.DeleteTaskLinkResponse, error) {
	from, to, kind, err := taskLinkEnds(req.TaskId, req.OtherTaskId, req.Kind)
	if err != nil {
		return nil, err
	}
	if err := s.repo.Tasks().DeleteTaskLink(ctx, from, to, kind, authsrv.GetAdminUsername(ctx)); err != nil {
		slog.Default().ErrorContext(ctx, "can't delete task link", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete task link")
	}
	return &pb_admin.DeleteTaskLinkResponse{}, nil
}

// taskLinkEnds — общая проверка и РАЗВОРОТ ПЕРСПЕКТИВЫ для обеих связочных ручек. Общая намеренно:
// добавление и снятие обязаны понимать один и тот же запрос одинаково, иначе связь, которую удалось
// создать, однажды не удалось бы снять тем же вызовом.
//
// Самосвязь отвергается ЗДЕСЬ, а не только CHECK'ом: chk_task_link_not_self ответил бы сырым 3819,
// которому хендлеру нечем стать, кроме пятисотки.
func taskLinkEnds(taskID, otherTaskID int32, k pb_common.TaskLinkKind) (int, int, entity.TaskLinkKind, error) {
	if taskID <= 0 || otherTaskID <= 0 {
		return 0, 0, "", status.Error(codes.InvalidArgument, "task_id and other_task_id are required")
	}
	if taskID == otherTaskID {
		return 0, 0, "", status.Error(codes.InvalidArgument, "a task cannot be linked to itself")
	}
	kind, swap, err := dto.ConvertPbTaskLinkKindToEntity(k)
	if err != nil {
		return 0, 0, "", status.Errorf(codes.InvalidArgument, "%v", err)
	}
	from, to := int(taskID), int(otherTaskID)
	if swap {
		from, to = to, from
	}
	return from, to, kind, nil
}

// DeleteTaskComment removes one's own remark (a super admin — any), за тем же вторым гейтом, что у
// DeleteLibraryFileComment: прочитать → сверить автора → удалить.
//
// Реплику читаем, а не верим запросу на слово: автора в запросе нет и не будет — иначе подпись под
// чужими словами стала бы полем формы.
func (s *Server) DeleteTaskComment(ctx context.Context, req *pb_admin.DeleteTaskCommentRequest) (*pb_admin.DeleteTaskCommentResponse, error) {
	if req.GetId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "comment id is required")
	}
	current, err := s.repo.Tasks().GetTaskCommentById(ctx, int(req.GetId()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "comment not found")
		}
		slog.Default().ErrorContext(ctx, "can't get task comment for delete", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete comment")
	}
	if !mayEditTaskComment(ctx, current) {
		return nil, status.Error(codes.PermissionDenied, taskCommentAuthorMsg)
	}
	if err := s.repo.Tasks().DeleteTaskComment(ctx, int(req.GetId())); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Гонка «прочитал → сравнил → удалил» стоит ровно этого: свою же реплику убрали между
			// чтением и записью, и NotFound здесь — правда.
			return nil, status.Error(codes.NotFound, "comment not found")
		}
		slog.Default().ErrorContext(ctx, "can't delete task comment", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't delete comment")
	}
	return &pb_admin.DeleteTaskCommentResponse{}, nil
}
