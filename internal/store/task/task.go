// Package task implements internal team kanban (task manager) storage.
package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
	"golang.org/x/text/unicode/norm"
)

// Pagination bounds for ListTasks. A board fetch wants the whole column set, so
// the default is generous; the cap still guards against an unbounded scan.
const (
	defaultPageLimit = 200
	maxPageLimit     = 1000
)

// TxFunc executes f within a transaction.
type TxFunc func(ctx context.Context, f func(context.Context, dependency.Repository) error) error

// Store implements dependency.Tasks.
type Store struct {
	storeutil.Base
	txFunc TxFunc
}

// New creates a new task store.
func New(base storeutil.Base, txFunc TxFunc) *Store {
	return &Store{Base: base, txFunc: txFunc}
}

// AddTask inserts a task (content + placement) with its labels and media,
// appending it to the end of its (board,status) column. The board comes from t.BoardRef (id wins,
// else legacy slug); when that is empty, from t.BoardId / t.Board. entity.ErrTaskBoardNotFound when
// it names no board. Returns the new id; t.BoardId and t.Board are filled with the resolved board.
func (s *Store) AddTask(ctx context.Context, t *entity.Task) (int, error) {
	var id int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		ref := t.BoardRef
		if ref.IsZero() {
			ref = entity.TaskBoardRef{Id: t.BoardId, Slug: t.Board}
		}
		board, err := resolveTaskBoard(ctx, rep.DB(), ref)
		if err != nil {
			return err
		}
		t.BoardId = board.Id
		t.Board = board.legacy()
		if err := ensureProjectTopic(ctx, rep.DB(), t.ProjectTopicId); err != nil {
			return err
		}
		// Tasks an older binary left unnumbered on this board go first, so numbers follow creation.
		if err := numberUnnumbered(ctx, rep.DB(), board.Id); err != nil {
			return err
		}
		number, err := allocTaskNumber(ctx, rep.DB(), board.Id)
		if err != nil {
			return err
		}
		t.BoardNumber = sql.NullInt32{Int32: int32(number), Valid: true}
		// Append to the end of the target column. Archived tasks are excluded from
		// position accounting (they are outside the visible sequence).
		pos, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COALESCE(MAX(position)+1, 0) FROM task WHERE board_id = :boardId AND status = :status AND archived_at IS NULL`,
			map[string]any{"boardId": board.Id, "status": string(t.Status)})
		if err != nil {
			return fmt.Errorf("failed to compute task position: %w", err)
		}
		params := taskContentParams(&t.TaskInsert)
		params["board"] = string(t.Board)
		params["boardId"] = board.Id
		params["boardNumber"] = number
		params["status"] = string(t.Status)
		params["position"] = pos
		params["createdBy"] = t.CreatedBy
		// Родитель едет прямо в INSERT — единственное место, где он приезжает не отдельным
		// SetTaskParent: стирать здесь нечего, карточки ещё нет. Несуществующий родитель умирает об
		// внешний ключ (1452), который хендлер переводит в InvalidArgument вместе с остальными
		// глубокими ссылками. Цикл при создании невозможен по построению: новорождённая карточка не
		// может быть ничьим предком.
		params["parentTaskId"] = t.ParentTaskId
		id, err = storeutil.ExecNamedLastId(ctx, rep.DB(), `
			INSERT INTO task (title, description, board, board_id, board_number, status, position, priority, due_date, start_date, created_by, tech_card_id, product_id, order_uuid, archive_id, fitting_id, production_run_id, sample_id, project_topic_id, parent_task_id, started_at)
			VALUES (:title, :description, :board, :boardId, :boardNumber, :status, :position, :priority, :dueDate, :startDate, :createdBy, :techCardId, :productId, :orderUuid, :archiveId, :fittingId, :productionRunId, :sampleId, :projectTopicId, :parentTaskId,
				CASE WHEN :status = 'in_progress' THEN UTC_TIMESTAMP() ELSE NULL END)`,
			params)
		if err != nil {
			return fmt.Errorf("failed to insert task: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(), `
			INSERT INTO task_status_history (task_id, from_status, to_status, changed_by)
			VALUES (:taskId, NULL, :toStatus, :changedBy)`, map[string]any{
			"taskId": id, "toStatus": string(t.Status), "changedBy": t.CreatedBy,
		}); err != nil {
			return fmt.Errorf("failed to insert initial task status history: %w", err)
		}
		if err := insertTaskLabels(ctx, rep.DB(), id, t.Labels); err != nil {
			return err
		}
		if err := insertTaskAssignees(ctx, rep.DB(), id, t.Assignees); err != nil {
			return err
		}
		createdOn, err := boardName(ctx, rep.DB(), board.Id)
		if err != nil {
			return err
		}
		if _, err := insertEvent(ctx, rep.DB(), eventIn{TaskId: id, Kind: entity.TaskEventCreated, Actor: t.CreatedBy, To: createdOn}); err != nil {
			return err
		}
		if err := recordAssigneeChanges(ctx, rep.DB(), id, nil, t.Assignees, t.CreatedBy); err != nil {
			return err
		}
		if err := insertTaskMedia(ctx, rep.DB(), id, t.MediaIds, t.MediaAnnotations); err != nil {
			return err
		}
		if err := insertTaskFiles(ctx, rep.DB(), id, t.FileIds); err != nil {
			return err
		}
		// The first description version, written by the creator; an empty description writes none.
		return recordTaskDescriptionVersion(ctx, rep.DB(), id, t.Description, t.CreatedBy, false)
	})
	if err != nil {
		return 0, fmt.Errorf("can't add task: %w", err)
	}
	return id, nil
}

// UpdateTask replaces a task's CONTENT and its labels/media. Placement
// (board/status/position) and created_by are left untouched. editor (the caller's username) is the
// author of the description version the write records (0504). Returns sql.ErrNoRows when no task
// with the given id exists.
func (s *Store) UpdateTask(ctx context.Context, id int, t *entity.TaskInsert, editor string) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		before, beforeAssignees, err := readTaskSnapshot(ctx, rep.DB(), id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sql.ErrNoRows
			}
			return fmt.Errorf("failed to read task before update: %w", err)
		}
		if err := ensureProjectTopic(ctx, rep.DB(), t.ProjectTopicId); err != nil {
			return err
		}
		if err := recordContentChanges(ctx, rep.DB(), id, before, beforeAssignees, t, editor); err != nil {
			return err
		}
		params := taskContentParams(t)
		params["id"] = id
		if err := storeutil.ExecNamed(ctx, rep.DB(), `
			UPDATE task SET
				title = :title,
				description = :description,
				priority = :priority,
				due_date = :dueDate,
				start_date = :startDate,
				tech_card_id = :techCardId,
				product_id = :productId,
				order_uuid = :orderUuid,
				archive_id = :archiveId,
				fitting_id = :fittingId,
				production_run_id = :productionRunId,
				sample_id = :sampleId,
				project_topic_id = :projectTopicId
			WHERE id = :id`, params); err != nil {
			return fmt.Errorf("failed to update task: %w", err)
		}
		if err := recordTaskDescriptionVersion(ctx, rep.DB(), id, t.Description, editor, t.DescriptionRestore); err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task_label WHERE task_id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to clear task labels: %w", err)
		}
		// Исполнители заменяются ЦЕЛИКОМ, как labels: форма карточки владеет списком, и присланный
		// пустой набор означает «исполнителей больше нет». Ссылка «связь принадлежит двум карточкам»,
		// из-за которой связи задач НЕ заменяются, здесь неприменима: исполнителя ставит одна форма.
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task_assignee WHERE task_id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to clear task assignees: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task_media WHERE task_id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to clear task media: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task_file WHERE task_id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to clear task files: %w", err)
		}
		if err := insertTaskLabels(ctx, rep.DB(), id, t.Labels); err != nil {
			return err
		}
		if err := insertTaskAssignees(ctx, rep.DB(), id, t.Assignees); err != nil {
			return err
		}
		if err := insertTaskMedia(ctx, rep.DB(), id, t.MediaIds, t.MediaAnnotations); err != nil {
			return err
		}
		return insertTaskFiles(ctx, rep.DB(), id, t.FileIds)
	})
	if err != nil {
		return fmt.Errorf("can't update task: %w", err)
	}
	return nil
}

// MoveTask changes a task's placement: board (zero ref = keep current; id wins over legacy slug),
// column (status), and position within that column, re-sequencing sibling positions so each
// column stays a gap-free 0..n-1 sequence. Returns sql.ErrNoRows when no active task with the
// given id exists, entity.ErrTaskBoardNotFound when the ref names no board.
func (s *Store) MoveTask(ctx context.Context, id int, board entity.TaskBoardRef, status entity.TaskStatus, position int, changedBy string) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// A manual move invalidates outstanding QA. Dragging back cannot resurrect a stale approval.
		if err := moveTaskTx(ctx, rep, id, board, status, position, changedBy); err != nil {
			return err
		}
		if status != entity.TaskStatusReview {
			return supersedeReview(ctx, rep.DB(), id)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't move task: %w", err)
	}
	return nil
}

// moveTaskTx keeps column positions and history consistent inside a review transition.
func moveTaskTx(ctx context.Context, rep dependency.Repository, id int, board entity.TaskBoardRef, status entity.TaskStatus, position int, changedBy string) error {
	// Only active tasks have a meaningful position in the gap-free sequence.
	// An archived task carries a frozen, out-of-band position, so moving it
	// would corrupt the active column — require it be active (NotFound
	// otherwise; unarchive first).
	cur, err := storeutil.QueryNamedOne[taskPlacement](ctx, rep.DB(),
		`SELECT board_id, status, position FROM task WHERE id = :id AND archived_at IS NULL`, map[string]any{"id": id})
	if err != nil {
		return err // wraps sql.ErrNoRows when missing or archived
	}
	if board.IsZero() {
		board = entity.TaskBoardRef{Id: cur.BoardId}
	}
	// The target row is read even when the board is kept: its slug gives the legacy task.board
	// value, and rewriting it also realigns a row an old binary left drifted.
	target, err := resolveTaskBoard(ctx, rep.DB(), board)
	if err != nil {
		return err
	}

	// Columns are re-sequenced from their ORDER, never shifted by arithmetic: a shift
	// (`position >= :pos`) assumes the column is already a gap-free 0..n-1, and a column
	// with a hole (a hard-deleted card, rows written by an older binary) then received
	// the card one or more slots above where it was dropped.
	//
	// 1) Place the task in its new column; its position is settled by step 3.
	if err := storeutil.ExecNamed(ctx, rep.DB(), `
			UPDATE task SET board_id = :boardId, board = :board, status = :status WHERE id = :id`,
		map[string]any{"boardId": target.Id, "board": string(target.legacy()), "status": string(status), "id": id}); err != nil {
		return fmt.Errorf("failed to place task: %w", err)
	}
	// A task that changes board takes the next number of its new board (LEK-12 → DES-40).
	if target.Id != cur.BoardId {
		if err := supersedeReview(ctx, rep.DB(), id); err != nil {
			return err
		}
		if err := renumberTask(ctx, rep.DB(), id, target.Id); err != nil {
			return err
		}
	}

	// 2) Close the gap left in the source column.
	if cur.BoardId != target.Id || cur.Status != status {
		if err := resequenceColumn(ctx, rep.DB(), cur.BoardId, cur.Status, 0, 0); err != nil {
			return fmt.Errorf("failed to compact source column: %w", err)
		}
	}

	// 3) Insert the task at `position` of the target column (clamped to its size) and
	// renumber the column 0..n-1.
	if err := resequenceColumn(ctx, rep.DB(), target.Id, status, id, position); err != nil {
		return fmt.Errorf("failed to place task in target column: %w", err)
	}

	// 4) Stamp the actual start the FIRST time the card enters in_progress. The
	// `started_at IS NULL` guard makes it idempotent — a later re-entry keeps the
	// original start.
	if status == entity.TaskStatusInProgress {
		if err := storeutil.ExecNamed(ctx, rep.DB(), `
				UPDATE task SET started_at = UTC_TIMESTAMP() WHERE id = :id AND started_at IS NULL`,
			map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to stamp task start: %w", err)
		}
	}
	// A board-only or position-only drag is not a status transition. Keep this inside the same
	// transaction as the task update so the card and its audit trail can never disagree.
	if cur.Status != status {
		if err := storeutil.ExecNamed(ctx, rep.DB(), `
				INSERT INTO task_status_history (task_id, from_status, to_status, changed_by)
				VALUES (:taskId, :fromStatus, :toStatus, :changedBy)`, map[string]any{
			"taskId": id, "fromStatus": string(cur.Status), "toStatus": string(status), "changedBy": changedBy,
		}); err != nil {
			return fmt.Errorf("failed to insert task status history: %w", err)
		}
		if err := recordFieldChange(ctx, rep.DB(), eventIn{TaskId: id, Kind: entity.TaskEventStatus, Actor: changedBy,
			From: string(cur.Status), To: string(status)}); err != nil {
			return err
		}
		if status == entity.TaskStatusDone {
			if err := recordBlockerDone(ctx, rep.DB(), id, changedBy); err != nil {
				return err
			}
		}
	}
	if target.Id != cur.BoardId {
		fromBoard, err := boardName(ctx, rep.DB(), cur.BoardId)
		if err != nil {
			return err
		}
		toBoard, err := boardName(ctx, rep.DB(), target.Id)
		if err != nil {
			return err
		}
		if err := recordFieldChange(ctx, rep.DB(), eventIn{TaskId: id, Kind: entity.TaskEventBoard, Actor: changedBy,
			From: fromBoard, To: toBoard}); err != nil {
			return err
		}
	}
	return nil
}

// DeleteTask deletes a task by id (labels, media, comments, checklist cascade) and closes the
// gap it leaves in its column, so active positions stay gap-free.
func (s *Store) DeleteTask(ctx context.Context, id int) error {
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		cur, err := storeutil.QueryNamedOne[taskPlacement](ctx, rep.DB(),
			`SELECT board_id, status, position FROM task WHERE id = :id AND archived_at IS NULL`, map[string]any{"id": id})
		active := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to read task placement: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task WHERE id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to delete task: %w", err)
		}
		if active {
			if err := resequenceColumn(ctx, rep.DB(), cur.BoardId, cur.Status, 0, 0); err != nil {
				return fmt.Errorf("failed to compact column after delete: %w", err)
			}
		}
		return nil
	})
}

// resequenceColumn renumbers the active cards of one (board, status) column 0..n-1 in their
// current order (position, then id). With insertId > 0 that card is taken out of the order and
// put back at index insertAt, clamped to the column. Archived cards keep their frozen position.
// Rows are locked, so two concurrent moves into one column serialise instead of interleaving.
func resequenceColumn(ctx context.Context, db dependency.DB, boardId int, status entity.TaskStatus, insertId, insertAt int) error {
	ids, err := storeutil.QueryListNamed[columnCard](ctx, db, `
		SELECT id FROM task
		WHERE board_id = :boardId AND status = :status AND archived_at IS NULL AND id != :insertId
		ORDER BY position, id
		FOR UPDATE`,
		map[string]any{"boardId": boardId, "status": string(status), "insertId": insertId})
	if err != nil {
		return fmt.Errorf("failed to read column: %w", err)
	}
	order := make([]int, 0, len(ids)+1)
	for _, c := range ids {
		order = append(order, c.Id)
	}
	if insertId > 0 {
		at := min(max(insertAt, 0), len(order))
		order = append(order[:at], append([]int{insertId}, order[at:]...)...)
	}
	for i, cardId := range order {
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE task SET position = :pos WHERE id = :id AND position <> :pos`,
			map[string]any{"pos": i, "id": cardId}); err != nil {
			return fmt.Errorf("failed to renumber card %d: %w", cardId, err)
		}
	}
	return nil
}

type columnCard struct {
	Id int `db:"id"`
}

// ArchiveTask soft-archives an active task (hidden from the board, restorable) and
// compacts its former (board,status) column so active positions stay gap-free.
// Returns sql.ErrNoRows when no active task with the given id exists.
func (s *Store) ArchiveTask(ctx context.Context, id int) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		cur, err := storeutil.QueryNamedOne[taskPlacement](ctx, rep.DB(),
			`SELECT board_id, status, position FROM task WHERE id = :id AND archived_at IS NULL`,
			map[string]any{"id": id})
		if err != nil {
			return err // wraps sql.ErrNoRows when missing or already archived
		}
		// Mark archived first, removing it from the active position sequence, then
		// compact the gap it left behind (the archived row is now excluded).
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE task SET archived_at = UTC_TIMESTAMP() WHERE id = :id`, map[string]any{"id": id}); err != nil {
			return fmt.Errorf("failed to archive task: %w", err)
		}
		if err := supersedeReview(ctx, rep.DB(), id); err != nil {
			return err
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(), `
			UPDATE task SET position = position - 1
			WHERE board_id = :boardId AND status = :status AND archived_at IS NULL AND position > :pos`,
			map[string]any{"boardId": cur.BoardId, "status": string(cur.Status), "pos": cur.Position}); err != nil {
			return fmt.Errorf("failed to compact column after archive: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't archive task: %w", err)
	}
	return nil
}

// UnarchiveTask restores an archived task, appending it to the end of its
// (board,status) column. Returns sql.ErrNoRows when no archived task with the id
// exists.
func (s *Store) UnarchiveTask(ctx context.Context, id int) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		cur, err := storeutil.QueryNamedOne[taskPlacement](ctx, rep.DB(),
			`SELECT board_id, status, position FROM task WHERE id = :id AND archived_at IS NOT NULL`,
			map[string]any{"id": id})
		if err != nil {
			return err // wraps sql.ErrNoRows when missing or not archived
		}
		pos, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COALESCE(MAX(position)+1, 0) FROM task WHERE board_id = :boardId AND status = :status AND archived_at IS NULL`,
			map[string]any{"boardId": cur.BoardId, "status": string(cur.Status)})
		if err != nil {
			return fmt.Errorf("failed to compute unarchive position: %w", err)
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE task SET archived_at = NULL, position = :pos WHERE id = :id`,
			map[string]any{"pos": pos, "id": id}); err != nil {
			return fmt.Errorf("failed to unarchive task: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("can't unarchive task: %w", err)
	}
	return nil
}

// AddTaskChecklistItem appends a checklist item to a task, returning the new id.
// Returns sql.ErrNoRows when no task with the given id exists.
func (s *Store) AddTaskChecklistItem(ctx context.Context, taskID int, content string) (int, error) {
	var id int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		exists, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM task WHERE id = :id`, map[string]any{"id": taskID})
		if err != nil {
			return fmt.Errorf("failed to check task existence: %w", err)
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		pos, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COALESCE(MAX(position)+1, 0) FROM task_checklist_item WHERE task_id = :id`,
			map[string]any{"id": taskID})
		if err != nil {
			return fmt.Errorf("failed to compute checklist position: %w", err)
		}
		id, err = storeutil.ExecNamedLastId(ctx, rep.DB(),
			`INSERT INTO task_checklist_item (task_id, content, position) VALUES (:taskId, :content, :position)`,
			map[string]any{"taskId": taskID, "content": content, "position": pos})
		if err != nil {
			return fmt.Errorf("failed to insert checklist item: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("can't add task checklist item: %w", err)
	}
	return id, nil
}

// SetTaskChecklistItemDone sets a checklist item's done flag. Returns
// sql.ErrNoRows when no item with the given id exists.
func (s *Store) SetTaskChecklistItemDone(ctx context.Context, id int, done bool) error {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		exists, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM task_checklist_item WHERE id = :id`, map[string]any{"id": id})
		if err != nil {
			return fmt.Errorf("failed to check checklist item existence: %w", err)
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		return storeutil.ExecNamed(ctx, rep.DB(),
			`UPDATE task_checklist_item SET is_done = :done WHERE id = :id`,
			map[string]any{"done": done, "id": id})
	})
	if err != nil {
		return fmt.Errorf("can't set task checklist item done: %w", err)
	}
	return nil
}

// DeleteTaskChecklistItem removes a checklist item by id (idempotent).
func (s *Store) DeleteTaskChecklistItem(ctx context.Context, id int) error {
	if err := storeutil.ExecNamed(ctx, s.DB,
		`DELETE FROM task_checklist_item WHERE id = :id`, map[string]any{"id": id}); err != nil {
		return fmt.Errorf("failed to delete task checklist item: %w", err)
	}
	return nil
}

// GetTaskById returns a task with its labels and resolved media.
func (s *Store) GetTaskById(ctx context.Context, id int) (*entity.Task, error) {
	// Before the read: it numbers a task an older binary left without a number.
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return nil, err
	}
	t, err := storeutil.QueryNamedOne[entity.Task](ctx, s.DB,
		`SELECT * FROM task WHERE id = :id`, map[string]any{"id": id})
	if err != nil {
		return nil, fmt.Errorf("failed to get task: %w", err)
	}
	labels, err := s.labelsByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	media, mediaAnnotations, err := s.mediaByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	checklist, err := s.checklistByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	t.Labels = labels[id]
	fileIDs, err := s.fileIdsByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	folderIDs, err := s.folderIdsByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	assignees, err := s.assigneesByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	links, err := s.linksByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	counts, err := s.subtaskCountsByTaskIds(ctx, []int{id})
	if err != nil {
		return nil, err
	}
	history, err := storeutil.QueryListNamed[entity.TaskStatusChange](ctx, s.DB, `
		SELECT id, task_id, from_status, to_status, changed_by, changed_at, approximate
		FROM task_status_history
		WHERE task_id = :id
		ORDER BY changed_at DESC, id DESC`, map[string]any{"id": id})
	if err != nil {
		return nil, fmt.Errorf("failed to get task status history: %w", err)
	}
	// Migration 0418 intentionally had no creation backfill. Migration 0419's legacy DONE row also
	// has from_status NULL, but approximate=1 marks it as a closing estimate, NOT a creation row.
	// Ignore that row when deciding whether to synthesize the only creation fact that can be stated
	// honestly for an older task: who created it and when, with both statuses unknown.
	hasInitialStatus := false
	for i := range history {
		if !history[i].FromStatus.Valid && !history[i].Approximate {
			hasInitialStatus = true
			break
		}
	}
	if !hasInitialStatus {
		history = append(history, entity.TaskStatusChange{
			TaskId:    t.Id,
			ChangedBy: t.CreatedBy,
			ChangedAt: t.CreatedAt,
		})
	}
	t.Media = media[id]
	t.MediaAnnotations = mediaAnnotations[id]
	t.Checklist = checklist[id]
	t.FileIds = fileIDs[id]
	t.FolderIds = folderIDs[id]
	t.Assignees = assignees[id]
	t.Links = links[id]
	t.SubtaskTotal = counts[id].Total
	t.SubtaskDone = counts[id].Done
	t.StatusHistory = history
	t.Ticker = FormatTaskTicker(tickers[t.BoardId], t.BoardNumber)
	return &t, nil
}

// ListTasks returns a paged, optionally filtered list of tasks (with labels and
// resolved media) plus the total number of matching tasks (ignoring pagination).
// Without a text query, rows are clustered by (board_id,status) and ordered by
// position so a board renders directly. Search results use relevance ordering.
func (s *Store) ListTasks(ctx context.Context, f entity.TaskListFilter) ([]entity.Task, int, error) {
	limit, offset := clampPagination(f.Limit, f.Offset)
	// Read first: it also derives a missing board ticker, which the ticker search below needs.
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return nil, 0, err
	}

	filterParams := map[string]any{}
	from := "task"
	where := ""
	hasClosedFilter := f.ClosedFrom.Valid || f.ClosedTo.Valid
	if hasClosedFilter {
		// One latest-DONE row per task, tie-broken exactly like GetTask history. The current task
		// status is checked separately below: an old closing event says nothing about a card that
		// has since been reopened.
		from += `
			JOIN (
				SELECT task_id, changed_at AS closed_at
				FROM (
					SELECT task_id, changed_at, id,
						ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY changed_at DESC, id DESC) AS row_num
					FROM task_status_history
					WHERE to_status = :closedStatus
				) ranked_task_done
				WHERE row_num = 1
			) task_closed ON task_closed.task_id = task.id`
		where += " AND task.status = :closedStatus"
		filterParams["closedStatus"] = string(entity.TaskStatusDone)
		if f.ClosedFrom.Valid {
			where += " AND task_closed.closed_at >= :closedFrom"
			filterParams["closedFrom"] = f.ClosedFrom.Time
		}
		if f.ClosedTo.Valid {
			where += " AND task_closed.closed_at < :closedTo"
			filterParams["closedTo"] = f.ClosedTo.Time
		}
	}
	queryPattern, queryTaskID, hasQuery := taskSearchParams(f.Query)
	// board_id wins; the legacy slug (an old client's enum) resolves through task_board, so a
	// seeded board that was deleted answers empty instead of matching a stale task.board string.
	if f.BoardId > 0 {
		where += " AND task.board_id = :boardId"
		filterParams["boardId"] = f.BoardId
	} else if f.Board != "" {
		where += " AND task.board_id = (SELECT tb.id FROM task_board tb WHERE tb.slug = :board)"
		filterParams["board"] = string(f.Board)
	}
	if f.Status != "" {
		where += " AND status = :status"
		filterParams["status"] = string(f.Status)
	}
	// ЧЛЕНСТВО, А НЕ РАВЕНСТВО. При многих исполнителях «мои задачи» обязаны находить и те, где я
	// второй, — иначе фильтр врал бы ровно в том случае, ради которого мультиасайн и заводили.
	// EXISTS по UNIQUE (task_id, username): индекс есть, подзапрос коррелированный.
	if f.Assignee != "" {
		where += " AND EXISTS (SELECT 1 FROM task_assignee ta WHERE ta.task_id = task.id AND ta.username = :assignee)"
		filterParams["assignee"] = f.Assignee
	}
	if f.TechCardId > 0 {
		where += " AND tech_card_id = :techCardId"
		filterParams["techCardId"] = f.TechCardId
	}
	if f.ProductId > 0 {
		where += " AND product_id = :productId"
		filterParams["productId"] = f.ProductId
	}
	if f.OrderUuid != "" {
		where += " AND order_uuid = :orderUuid"
		filterParams["orderUuid"] = f.OrderUuid
	}
	if f.ArchiveId > 0 {
		where += " AND archive_id = :archiveId"
		filterParams["archiveId"] = f.ArchiveId
	}
	if f.FittingId > 0 {
		where += " AND fitting_id = :fittingId"
		filterParams["fittingId"] = f.FittingId
	}
	if f.ProductionRunId > 0 {
		where += " AND production_run_id = :productionRunId"
		filterParams["productionRunId"] = f.ProductionRunId
	}
	if f.SampleId > 0 {
		where += " AND sample_id = :sampleId"
		filterParams["sampleId"] = f.SampleId
	}
	// «КАКИЕ ЗАДАЧИ У ЭТОГО ПРОЕКТА» — ФИЛЬТР, А НЕ ОТДЕЛЬНЫЙ RPC (0322). Это тот же список задач,
	// просто суженный, поэтому он ходит под тем же rd(tasks), что и доска. Новый RPC завёл бы
	// второй путь к тем же данным, и его правам нечем было бы помешать однажды разойтись — проект
	// стал бы боковым каналом к задачам, которых человек иначе не видит.
	//
	// Существование темы здесь НЕ проверяется, как и у семи соседей: несуществующий проект отдаёт
	// пустой список, а не отличимый отказ, — иначе чтение стало бы оракулом по темам.
	if f.ProjectTopicId > 0 {
		where += " AND project_topic_id = :projectTopicId"
		filterParams["projectTopicId"] = f.ProjectTopicId
	}
	// «САБТАСКИ ЭТОЙ ЗАДАЧИ» — тот же список, просто суженный, по тому же доводу о правах, что у
	// project_topic_id выше. Несуществующий родитель отдаёт пустоту, а не отличимый отказ.
	if f.ParentTaskId > 0 {
		where += " AND parent_task_id = :parentTaskId"
		filterParams["parentTaskId"] = f.ParentTaskId
	}
	// Active-only by default: archived tasks are hidden from the board unless
	// explicitly requested.
	if !f.IncludeArchived {
		where += " AND archived_at IS NULL"
	}
	if hasQuery {
		where += ` AND (
			LOWER(task.title) LIKE :queryPattern ESCAPE '\\'
			OR LOWER(task.description) LIKE :queryPattern ESCAPE '\\'
			OR EXISTS (
				SELECT 1 FROM task_comment tc
				WHERE tc.task_id = task.id
					AND LOWER(tc.body) LIKE :queryPattern ESCAPE '\\'
			)
			OR EXISTS (
				SELECT 1 FROM task_checklist_item tci
				WHERE tci.task_id = task.id
					AND LOWER(tci.content) LIKE :queryPattern ESCAPE '\\'
			)`
		filterParams["queryPattern"] = queryPattern
		if queryTaskID > 0 {
			where += " OR task.id = :queryTaskId"
			filterParams["queryTaskId"] = queryTaskID
		}
		if bare := bareBoardNumberQuery(f.Query); bare > 0 {
			// Bare digits (no #) are also a board number: 67 finds LEK-67 and DES-67.
			where += " OR task.board_number = :queryBareNumber"
			filterParams["queryBareNumber"] = bare
		}
		if ticker, number, ok := parseTickerQuery(f.Query); ok {
			where += " OR (task.board_number = :queryBoardNumber AND task.board_id = (SELECT qtb.id FROM task_board qtb WHERE qtb.ticker = :queryTicker))"
			filterParams["queryBoardNumber"] = number
			filterParams["queryTicker"] = ticker
		}
		where += ")"
	}

	total, err := storeutil.QueryCountNamed(ctx, s.DB,
		fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE 1=1%s`, from, where), filterParams)
	if err != nil {
		return nil, 0, fmt.Errorf("can't count tasks: %w", err)
	}

	filterParams["limit"] = limit
	filterParams["offset"] = offset
	var query string
	if hasClosedFilter {
		query = fmt.Sprintf(`
			SELECT task.* FROM %s
			WHERE 1=1%s
			ORDER BY task_closed.closed_at %s, task.id %s
			LIMIT :limit OFFSET :offset`, from, where, f.OrderFactor.String(), f.OrderFactor.String())
	} else if hasQuery {
		query = fmt.Sprintf(`
			SELECT task.* FROM %s
			WHERE 1=1%s
			ORDER BY archived_at IS NOT NULL,
				CASE WHEN LOWER(title) LIKE :queryPattern ESCAPE '\\' THEN 0 ELSE 1 END,
				id DESC
			LIMIT :limit OFFSET :offset`, from, where)
	} else {
		query = fmt.Sprintf(`
			SELECT task.* FROM %s
			WHERE 1=1%s
			ORDER BY board_id, status, position %s, id %s
			LIMIT :limit OFFSET :offset`, from, where, f.OrderFactor.String(), f.OrderFactor.String())
	}

	tasks, err := storeutil.QueryListNamed[entity.Task](ctx, s.DB, query, filterParams)
	if err != nil {
		return nil, 0, fmt.Errorf("can't list tasks: %w", err)
	}
	if len(tasks) == 0 {
		return tasks, total, nil
	}
	fillTaskTickers(tasks, tickers)
	ids := make([]int, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.Id)
	}
	labels, err := s.labelsByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	media, mediaAnnotations, err := s.mediaByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	fileIDs, err := s.fileIdsByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	checklist, err := s.checklistByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	// Три батч-чтения волны, в той же форме, что и четыре соседних выше. N+1 нет ни в одном:
	// связи — один запрос UNION'ом на обе стороны, счётчики — один GROUP BY.
	assignees, err := s.assigneesByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	links, err := s.linksByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	counts, err := s.subtaskCountsByTaskIds(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range tasks {
		tasks[i].Labels = labels[tasks[i].Id]
		tasks[i].Media = media[tasks[i].Id]
		tasks[i].Assignees = assignees[tasks[i].Id]
		tasks[i].Links = links[tasks[i].Id]
		tasks[i].SubtaskTotal = counts[tasks[i].Id].Total
		tasks[i].SubtaskDone = counts[tasks[i].Id].Done
		// Указания едут и в списке тоже. Не потому, что доска их рисует — карточку редактируют на
		// детальной странице, а она читает GetTask, — а потому, что Task.task это ОДНА проекция
		// содержимого, и поле, молча пропадающее в одном из двух путей чтения, — это ровно тот
		// способ, которым рождается «редактор сохранил карточку без него».
		tasks[i].MediaAnnotations = mediaAnnotations[tasks[i].Id]
		tasks[i].Checklist = checklist[tasks[i].Id]
		tasks[i].FileIds = fileIDs[tasks[i].Id]
	}
	if err := s.attachTaskMatches(ctx, tasks, f.Query); err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}

// GetTaskClosedByIds returns the latest transition into DONE for each requested task that has one.
// It is intentionally one batched query: ListTasks uses the result as response metadata and must
// not turn a DONE-heavy page into one history read per card.
func (s *Store) GetTaskClosedByIds(ctx context.Context, ids []int) (map[int]entity.TaskClosed, error) {
	if len(ids) == 0 {
		return map[int]entity.TaskClosed{}, nil
	}
	rows, err := storeutil.QueryListNamed[entity.TaskClosed](ctx, s.DB, `
		WITH ranked_task_done AS (
			SELECT task_id, changed_at AS closed_at, changed_by AS closed_by, approximate,
				ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY changed_at DESC, id DESC) AS row_num
			FROM task_status_history
			WHERE task_id IN (:ids) AND to_status = :doneStatus
		)
		SELECT task_id, closed_at, closed_by, approximate
		FROM ranked_task_done
		WHERE row_num = 1`, map[string]any{
		"ids": ids, "doneStatus": string(entity.TaskStatusDone),
	})
	if err != nil {
		return nil, fmt.Errorf("can't load task closing metadata: %w", err)
	}
	out := make(map[int]entity.TaskClosed, len(rows))
	for i := range rows {
		out[rows[i].TaskId] = rows[i]
	}
	return out, nil
}

// GetTaskTimingByIds returns one status-age row for every requested task. The latest history row
// whose destination matches the task's current status is authoritative. Legacy tasks without such
// a row fall back to started_at for in-progress work when available, otherwise updated_at, and are
// marked approximate. The whole page is resolved in one query.
func (s *Store) GetTaskTimingByIds(ctx context.Context, ids []int) (map[int]entity.TaskTiming, error) {
	if len(ids) == 0 {
		return map[int]entity.TaskTiming{}, nil
	}
	rows, err := storeutil.QueryListNamed[entity.TaskTiming](ctx, s.DB, `
		WITH requested_task AS (
			SELECT id, status, started_at, updated_at
			FROM task
			WHERE id IN (:ids)
		), ranked_current_status AS (
			SELECT tsh.task_id, tsh.changed_at AS status_since, tsh.approximate,
				ROW_NUMBER() OVER (
					PARTITION BY tsh.task_id
					ORDER BY tsh.changed_at DESC, tsh.id DESC
				) AS row_num
			FROM task_status_history tsh
			JOIN requested_task ON requested_task.id = tsh.task_id
				AND requested_task.status = tsh.to_status
		)
		SELECT requested_task.id AS task_id,
			COALESCE(
				ranked_current_status.status_since,
				CASE
					WHEN requested_task.status = :inProgressStatus
						THEN COALESCE(requested_task.started_at, requested_task.updated_at)
					ELSE requested_task.updated_at
				END
			) AS status_since,
			CASE
				WHEN ranked_current_status.task_id IS NULL THEN 1
				ELSE ranked_current_status.approximate
			END AS approximate
		FROM requested_task
		LEFT JOIN ranked_current_status ON ranked_current_status.task_id = requested_task.id
			AND ranked_current_status.row_num = 1`, map[string]any{
		"ids": ids, "inProgressStatus": string(entity.TaskStatusInProgress),
	})
	if err != nil {
		return nil, fmt.Errorf("can't load task timing metadata: %w", err)
	}
	out := make(map[int]entity.TaskTiming, len(rows))
	for i := range rows {
		out[rows[i].TaskId] = rows[i]
	}
	return out, nil
}

// ListTaskIdsToAutoArchive returns active cards whose current status is DONE and whose latest
// transition into DONE is strictly older than closedBefore. Approximate migration rows participate
// naturally: they have the same to_status and changed_at shape as exact transitions.
func (s *Store) ListTaskIdsToAutoArchive(ctx context.Context, closedBefore time.Time) ([]int, error) {
	ids, err := storeutil.QueryScalarListNamed[int](ctx, s.DB, `
		WITH ranked_task_done AS (
			SELECT task_id, changed_at AS closed_at,
				ROW_NUMBER() OVER (PARTITION BY task_id ORDER BY changed_at DESC, id DESC) AS row_num
			FROM task_status_history
			WHERE to_status = :doneStatus
		)
		SELECT task.id
		FROM task
		JOIN ranked_task_done
			ON ranked_task_done.task_id = task.id AND ranked_task_done.row_num = 1
		WHERE task.status = :doneStatus
			AND task.archived_at IS NULL
			AND ranked_task_done.closed_at < :closedBefore
		ORDER BY ranked_task_done.closed_at, task.id`, map[string]any{
		"doneStatus": string(entity.TaskStatusDone), "closedBefore": closedBefore,
	})
	if err != nil {
		return nil, fmt.Errorf("can't list tasks eligible for auto-archive: %w", err)
	}
	return ids, nil
}

// taskSearchNeedle normalizes a non-blank user query for both the SQL predicate and the page-only
// match projection. A leading # is presentation for ids, so the digits are still searched as text
// in every other field.
func taskSearchNeedle(raw string) (needle string, taskID int, ok bool) {
	query := strings.TrimSpace(raw)
	if query == "" {
		return "", 0, false
	}

	needle = query
	digits := strings.TrimPrefix(query, "#")
	if digits != "" && isASCIIDigits(digits) {
		needle = digits
		if parsed, err := strconv.ParseInt(digits, 10, 32); err == nil && parsed > 0 {
			taskID = int(parsed)
		}
	}
	return needle, taskID, true
}

// taskSearchParams turns the normalized needle into a literal LIKE pattern.
func taskSearchParams(raw string) (pattern string, taskID int, ok bool) {
	needle, taskID, ok := taskSearchNeedle(raw)
	if !ok {
		return "", 0, false
	}
	escaped := strings.NewReplacer(
		`\`, `\\`,
		`%`, `\%`,
		`_`, `\_`,
	).Replace(strings.ToLower(needle))
	return "%" + escaped + "%", taskID, true
}

type taskMatchTextRow struct {
	TaskId       int    `db:"task_id"`
	Field        string `db:"field"`
	MatchText    string `db:"match_text"`
	FieldOrder   int    `db:"field_order"`
	ItemPosition int    `db:"item_position"`
	ItemId       int    `db:"item_id"`
}

// attachTaskMatches computes one match row for every task on the returned page. The main search
// query stays unchanged: comments and checklist text are fetched together in one page-bounded
// query, then field priority and UTF-8-safe snippets are resolved in Go.
func (s *Store) attachTaskMatches(ctx context.Context, tasks []entity.Task, rawQuery string) error {
	needle, queryTaskID, ok := taskSearchNeedle(rawQuery)
	if !ok || len(tasks) == 0 {
		return nil
	}
	ids := make([]int, 0, len(tasks))
	for i := range tasks {
		ids = append(ids, tasks[i].Id)
	}
	rows, err := storeutil.QueryListNamed[taskMatchTextRow](ctx, s.DB, `
		SELECT task_id, 'comment' AS field, body AS match_text,
			0 AS field_order, 0 AS item_position, id AS item_id
		FROM task_comment
		WHERE task_id IN (:ids)
		UNION ALL
		SELECT task_id, 'checklist' AS field, content AS match_text,
			1 AS field_order, position AS item_position, id AS item_id
		FROM task_checklist_item
		WHERE task_id IN (:ids)
		ORDER BY task_id, field_order, item_position, item_id`, map[string]any{"ids": ids})
	if err != nil {
		return fmt.Errorf("can't load task search match text: %w", err)
	}
	byTaskID := make(map[int][]taskMatchTextRow, len(tasks))
	for i := range rows {
		byTaskID[rows[i].TaskId] = append(byTaskID[rows[i].TaskId], rows[i])
	}

	for i := range tasks {
		match := taskMatchForTask(&tasks[i], byTaskID[tasks[i].Id], needle, queryTaskID, rawQuery)
		if match == nil {
			// The page came from the same literal, case-insensitive predicate. Treat a divergence as an
			// invariant failure instead of returning fewer match rows than tasks.
			return fmt.Errorf("can't identify search match for task %d", tasks[i].Id)
		}
		tasks[i].Match = match
	}
	return nil
}

func taskMatchForTask(
	task *entity.Task,
	rows []taskMatchTextRow,
	needle string,
	queryTaskID int,
	rawQuery string,
) *entity.TaskMatch {
	if _, _, ok := taskSearchRuneSpan(task.Title, needle); ok {
		return &entity.TaskMatch{TaskId: task.Id, Field: "title"}
	}
	if queryTaskID > 0 && task.Id == queryTaskID {
		return &entity.TaskMatch{TaskId: task.Id, Field: "id"}
	}
	if task.BoardNumber.Valid {
		number := int(task.BoardNumber.Int32)
		// By number, not by the formatted ticker: a board renamed between the page query and the
		// ticker read must not turn a ticker hit into a missing match.
		if _, n, ok := parseTickerQuery(rawQuery); ok && n == number {
			return &entity.TaskMatch{TaskId: task.Id, Field: "ticker"}
		}
		if bare := bareBoardNumberQuery(rawQuery); bare > 0 && bare == number {
			return &entity.TaskMatch{TaskId: task.Id, Field: "ticker"}
		}
	}
	if task.Description.Valid {
		if snippet, ok := taskMatchSnippet(task.Description.String, needle); ok {
			return &entity.TaskMatch{TaskId: task.Id, Field: "description", Snippet: snippet}
		}
	}
	for i := range rows {
		if snippet, ok := taskMatchSnippet(rows[i].MatchText, needle); ok {
			return &entity.TaskMatch{TaskId: task.Id, Field: rows[i].Field, Snippet: snippet}
		}
	}
	return nil
}

const taskMatchSnippetRunes = 80

// taskMatchSnippet returns about 80 whole runes around the first hit. It first cuts by rune index,
// then collapses whitespace so newlines cannot leak into the one-line search result.
func taskMatchSnippet(value, needle string) (string, bool) {
	hitStart, hitEnd, ok := taskSearchRuneSpan(value, needle)
	if !ok {
		return "", false
	}
	runes := []rune(value)
	windowStart, windowEnd := hitStart, hitEnd
	hitLen := hitEnd - hitStart
	if hitLen < taskMatchSnippetRunes {
		remaining := taskMatchSnippetRunes - hitLen
		windowStart = max(0, hitStart-remaining/2)
		windowEnd = min(len(runes), hitEnd+(remaining-remaining/2))
		// Reuse space lost at one edge so ordinary snippets stay close to 80 runes.
		if windowStart == 0 && windowEnd < len(runes) {
			windowEnd = min(len(runes), taskMatchSnippetRunes)
		}
		if windowEnd == len(runes) && windowStart > 0 {
			windowStart = max(0, len(runes)-taskMatchSnippetRunes)
		}
	}
	snippet := strings.Join(strings.Fields(string(runes[windowStart:windowEnd])), " ")
	if windowStart > 0 {
		snippet = "…" + snippet
	}
	if windowEnd < len(runes) {
		snippet += "…"
	}
	return snippet, true
}

// taskSearchRuneSpan locates the first case/accent-insensitive hit and maps it back to original
// rune indexes. Removing combining marks mirrors the default MySQL 8 *_ai_ci collation closely
// enough that every SQL hit still receives a Go-computed projection; the index map keeps cuts safe
// for precomposed Cyrillic/Latin characters.
func taskSearchRuneSpan(value, needle string) (start, end int, ok bool) {
	haystack, indexes := taskSearchFoldedRunes(value)
	wanted, _ := taskSearchFoldedRunes(needle)
	if len(wanted) == 0 || len(wanted) > len(haystack) {
		return 0, 0, false
	}
	for i := 0; i <= len(haystack)-len(wanted); i++ {
		matched := true
		for j := range wanted {
			if haystack[i+j] != wanted[j] {
				matched = false
				break
			}
		}
		if matched {
			return indexes[i], indexes[i+len(wanted)-1] + 1, true
		}
	}
	return 0, 0, false
}

func taskSearchFoldedRunes(value string) (folded []rune, originalIndexes []int) {
	runes := []rune(value)
	for i, r := range runes {
		for _, normalized := range []rune(norm.NFD.String(strings.ToLower(string(r)))) {
			if unicode.Is(unicode.Mn, normalized) {
				continue
			}
			folded = append(folded, normalized)
			originalIndexes = append(originalIndexes, i)
		}
	}
	return folded, originalIndexes
}

func isASCIIDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// AddTaskComment appends a comment to a task with the given author, returning the
// new id. Returns sql.ErrNoRows when no task with the comment's task_id exists.
func (s *Store) AddTaskComment(ctx context.Context, c *entity.TaskCommentInsert, author string) (int, error) {
	var id int
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		exists, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM task WHERE id = :id`, map[string]any{"id": c.TaskId})
		if err != nil {
			return fmt.Errorf("failed to check task existence: %w", err)
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		// ДВЕ ПОЛОВИНЫ АВТОРСТВА ЗАПИСЫВАЮТСЯ ОДНИМ ОПЕРАТОРОМ — приём взят у AddComment библиотеки
		// (0316) вместе с доводом: живая ссылка ВЫВОДИТСЯ из той же строки username, а не приезжает
		// вторым параметром. Дай прислать их порознь — и однажды приедет реплика, у которой строка
		// говорит «pasha», а ссылка ведёт на kirill. Аккаунта с таким именем нет — NULL, и это не
		// ошибка: строка-факт остаётся, а удалить такую реплику сможет только супер.
		id, err = storeutil.ExecNamedLastId(ctx, rep.DB(), `
			INSERT INTO task_comment (task_id, author, author_id, body)
			VALUES (:taskId, :author, (SELECT a.id FROM admins a WHERE a.username = :author), :body)`,
			map[string]any{"taskId": c.TaskId, "author": author, "body": c.Body})
		if err != nil {
			return fmt.Errorf("failed to insert task comment: %w", err)
		}
		// The commenter follows the task from now on (followers reads task_comment, written above).
		return notifyFollowers(ctx, rep.DB(), eventIn{TaskId: c.TaskId, Kind: entity.TaskEventComment, Actor: author,
			To: c.Body, CommentId: id})
	})
	if err != nil {
		return 0, fmt.Errorf("can't add task comment: %w", err)
	}
	return id, nil
}

// ListTaskComments returns a task's comments, oldest first.
func (s *Store) ListTaskComments(ctx context.Context, taskID int) ([]entity.TaskComment, error) {
	comments, err := storeutil.QueryListNamed[entity.TaskComment](ctx, s.DB,
		`SELECT `+taskCommentColumns+` FROM task_comment WHERE task_id = :taskId ORDER BY created_at, id`,
		map[string]any{"taskId": taskID})
	if err != nil {
		return nil, fmt.Errorf("can't list task comments: %w", err)
	}
	return comments, nil
}

// taskCommentColumns — единственный список колонок ленты задачи. Звёздочку писать нельзя: entity
// сканируется StructScan-ом, и добавленная колонка без поля в структуре уронила бы КАЖДОЕ чтение
// ленты, а не то место, где её забыли описать (то же правило, что у commentColumns библиотеки).
const taskCommentColumns = `id, task_id, author, author_id, body, created_at`

// GetTaskCommentById reads one remark — это то, что читает правило «только свою» ПЕРЕД удалением:
// автор хранится, а не приезжает в запросе. sql.ErrNoRows проходит наружу нетронутым.
func (s *Store) GetTaskCommentById(ctx context.Context, id int) (*entity.TaskComment, error) {
	c, err := storeutil.QueryNamedOne[entity.TaskComment](ctx, s.DB,
		`SELECT `+taskCommentColumns+` FROM task_comment WHERE id = :id`,
		map[string]any{"id": id})
	if err != nil {
		return nil, err // sql.ErrNoRows passes through untouched
	}
	return &c, nil
}

// DeleteTaskComment removes one remark. sql.ErrNoRows, если удалять было нечего, — НЕ молчаливая
// идемпотентность: «удалено» про то, чего нет, оставляет реплику на экране и человека в уверенности,
// что она ушла. Ровно как DeleteComment библиотеки (0316).
//
// Право проверяет ХЕНДЛЕР: стор не знает, кто зовущий, и размазать правило по двум слоям значило бы
// дать ему разойтись молча.
func (s *Store) DeleteTaskComment(ctx context.Context, id int) error {
	rows, err := storeutil.ExecNamedRows(ctx, s.DB,
		`DELETE FROM task_comment WHERE id = :id`, map[string]any{"id": id})
	if err != nil {
		return fmt.Errorf("can't delete task comment: %w", err)
	}
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// taskPlacement is the placement subset of a task row, read for a move.
type taskPlacement struct {
	BoardId  int               `db:"board_id"`
	Status   entity.TaskStatus `db:"status"`
	Position int               `db:"position"`
}

func clampPagination(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = defaultPageLimit
	}
	if limit > maxPageLimit {
		limit = maxPageLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func taskContentParams(t *entity.TaskInsert) map[string]any {
	return map[string]any{
		"title":       t.Title,
		"description": t.Description,
		// Колонки assignee здесь БОЛЬШЕ НЕТ: исполнители живут в task_assignee (0337). Колонка
		// осиротела и ждёт отдельной миграции на снос — README-pending-drops.md.
		"priority":        string(t.Priority),
		"dueDate":         t.DueDate,
		"startDate":       t.StartDate,
		"techCardId":      t.TechCardId,
		"productId":       t.ProductId,
		"orderUuid":       t.OrderUuid,
		"archiveId":       t.ArchiveId,
		"fittingId":       t.FittingId,
		"productionRunId": t.ProductionRunId,
		"sampleId":        t.SampleId,
		"projectTopicId":  t.ProjectTopicId,
	}
}

// ensureProjectTopic отказывает, если карточку привязывают к теме, которая НЕ проект (0322).
//
// ЗАЧЕМ ВООБЩЕ ПРОВЕРКА, РАЗ ЕСТЬ ВНЕШНИЙ КЛЮЧ. Ключ здесь не срабатывает вовсе: тема
// СУЩЕСТВУЕТ, она просто ярлык. CHECK'ом это невыразимо без денормализации `kind` в `task`, а
// ретроактивный CHECK к тому же проверяет ВСЮ историю таблицы и останавливает старт прода.
//
// ВНУТРИ ПИШУЩЕЙ ТРАНЗАКЦИИ, А НЕ ПЕРЕД НЕЙ. Транзакции стора идут в SERIALIZABLE, поэтому чтение
// `kind` запирает строку темы, и параллельное понижение проекта в ярлык (UpdateTopicMeta, которое
// в той же транзакции обнуляет ссылки задач) не может проскочить между проверкой и записью.
// Снаружи транзакции проверка была бы фикцией: под обычным снимком повторное чтение вернуло бы ту
// же устаревшую картину.
//
// НЕСУЩЕСТВУЮЩАЯ ТЕМА ПРОПУСКАЕТСЯ НАМЕРЕННО — на неё ответит внешний ключ (1452), который
// хендлер переводит в тот же InvalidArgument, что и для остальных семи глубоких ссылок. Иначе
// пришлось бы вернуть отсюда sql.ErrNoRows, а в UpdateTask он уже занят смыслом «задачи нет» и
// хендлер ответил бы «task not found» на живую задачу с опечаткой в id темы.
func ensureProjectTopic(ctx context.Context, db dependency.DB, ref sql.NullInt32) error {
	if !ref.Valid {
		return nil
	}
	kind, err := storeutil.QueryNamedOne[struct {
		Kind entity.FileTopicKind `db:"kind"`
	}](ctx, db, `SELECT kind FROM file_topic WHERE id = :id`,
		map[string]any{"id": ref.Int32})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("failed to check file topic kind: %w", err)
	}
	if kind.Kind != entity.FileTopicKindProject {
		return entity.ErrTaskNeedsProjectTopic
	}
	return nil
}

func insertTaskLabels(ctx context.Context, db dependency.DB, taskID int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	rows := make([]map[string]any, 0, len(labels))
	for i, l := range labels {
		rows = append(rows, map[string]any{
			"task_id":       taskID,
			"label":         l,
			"display_order": i,
		})
	}
	if err := storeutil.BulkInsert(ctx, db, "task_label", rows); err != nil {
		return fmt.Errorf("failed to insert task labels: %w", err)
	}
	return nil
}

// insertTaskAssignees writes the card's assignees — точная копия формы insertTaskLabels, включая
// полную замену вызывающим и display_order по позиции в списке.
//
// Дедуп и обрезка делаются в dto, как у labels: сюда список приезжает уже чистым, и UNIQUE
// (task_id, username) — второй рубеж, а не первый.
func insertTaskAssignees(ctx context.Context, db dependency.DB, taskID int, assignees []string) error {
	if len(assignees) == 0 {
		return nil
	}
	rows := make([]map[string]any, 0, len(assignees))
	for i, a := range assignees {
		rows = append(rows, map[string]any{
			"task_id":       taskID,
			"username":      a,
			"display_order": i,
		})
	}
	if err := storeutil.BulkInsert(ctx, db, "task_assignee", rows); err != nil {
		return fmt.Errorf("failed to insert task assignees: %w", err)
	}
	return nil
}

type taskAssigneeRow struct {
	TaskID   int    `db:"task_id"`
	Username string `db:"username"`
}

// assigneesByTaskIds — батч-чтение исполнителей страницы, форма labelsByTaskIds.
//
// ORDER BY ... display_order, id: display_order не уникален (UNIQUE стоит по паре task/username), и
// без добивки id два исполнителя с одинаковой позицией менялись бы местами от чтения к чтению —
// круговой рейс формы обязан быть стабильным.
func (s *Store) assigneesByTaskIds(ctx context.Context, ids []int) (map[int][]string, error) {
	if len(ids) == 0 {
		return map[int][]string{}, nil
	}
	rows, err := storeutil.QueryListNamed[taskAssigneeRow](ctx, s.DB, `
		SELECT task_id, username
		FROM task_assignee
		WHERE task_id IN (:ids)
		ORDER BY task_id, display_order, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("can't load task assignees: %w", err)
	}
	out := make(map[int][]string, len(ids))
	for _, r := range rows {
		out[r.TaskID] = append(out[r.TaskID], r.Username)
	}
	return out, nil
}

// insertTaskMedia links media to a card together with the annotations drawn on
// each image (0313). Annotations live on the media row itself: they are read and
// written only as a whole with their image, and a detached set is unreachable.
func insertTaskMedia(ctx context.Context, db dependency.DB, taskID int, mediaIDs []int, annotations []entity.TaskMediaAnnotations) error {
	if len(mediaIDs) == 0 {
		return nil
	}
	byMedia := make(map[int][]entity.TechCardAnnotation, len(annotations))
	for _, a := range annotations {
		byMedia[a.MediaId] = a.Annotations
	}
	rows := make([]map[string]any, 0, len(mediaIDs))
	for i, mid := range mediaIDs {
		// «Указаний нет» пишется ПУСТЫМ МАССИВОМ, а не NULL: два способа сказать одно заставили бы
		// каждого читателя их различать (довод 0308). NULL остаётся только на строках, записанных
		// до 0313.
		list := byMedia[mid]
		if list == nil {
			list = []entity.TechCardAnnotation{}
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return fmt.Errorf("failed to marshal task media annotations (media %d): %w", mid, err)
		}
		rows = append(rows, map[string]any{
			"task_id":       taskID,
			"media_id":      mid,
			"display_order": i,
			"annotations":   string(raw),
		})
	}
	if err := storeutil.BulkInsert(ctx, db, "task_media", rows); err != nil {
		return fmt.Errorf("failed to insert task media: %w", err)
	}
	return nil
}

// insertTaskFiles links library files to a card, mirroring insertTaskMedia. A
// non-existent file id surfaces as a foreign-key violation, which the API layer
// maps to InvalidArgument rather than a 500.
func insertTaskFiles(ctx context.Context, db dependency.DB, taskID int, fileIDs []int) error {
	if len(fileIDs) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(fileIDs))
	rows := make([]map[string]any, 0, len(fileIDs))
	for _, fid := range fileIDs {
		if fid <= 0 {
			continue
		}
		// The same file attached twice is one attachment, not an error: the picker
		// can legitimately hand us a duplicate, and uniq_task_file would otherwise
		// fail the whole save.
		if _, ok := seen[fid]; ok {
			continue
		}
		seen[fid] = struct{}{}
		rows = append(rows, map[string]any{
			"task_id":       taskID,
			"file_id":       fid,
			"display_order": len(rows),
		})
	}
	if len(rows) == 0 {
		return nil
	}
	if err := storeutil.BulkInsert(ctx, db, "task_file", rows); err != nil {
		return fmt.Errorf("failed to insert task files: %w", err)
	}
	return nil
}

type taskFileRow struct {
	TaskID int `db:"task_id"`
	FileID int `db:"file_id"`
}

// fileIdsByTaskIds returns only the ids. Resolving the files themselves is the
// handler's job: the task store must not depend on the files store, and the
// resolved form carries presigned urls that only make sense per response.
func (s *Store) fileIdsByTaskIds(ctx context.Context, ids []int) (map[int][]int, error) {
	if len(ids) == 0 {
		return map[int][]int{}, nil
	}
	rows, err := storeutil.QueryListNamed[taskFileRow](ctx, s.DB, `
		SELECT task_id, file_id
		FROM task_file
		WHERE task_id IN (:ids)
		ORDER BY task_id, display_order, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("can't load task files: %w", err)
	}
	out := make(map[int][]int, len(ids))
	for _, r := range rows {
		out[r.TaskID] = append(out[r.TaskID], r.FileID)
	}
	return out, nil
}

type taskFolderRow struct {
	TaskID   int `db:"task_id"`
	FolderID int `db:"folder_id"`
}

// folderIdsByTaskIds returns the attached library folder ids per task, in display order.
func (s *Store) folderIdsByTaskIds(ctx context.Context, ids []int) (map[int][]int, error) {
	if len(ids) == 0 {
		return map[int][]int{}, nil
	}
	rows, err := storeutil.QueryListNamed[taskFolderRow](ctx, s.DB, `
		SELECT task_id, folder_id
		FROM task_folder
		WHERE task_id IN (:ids)
		ORDER BY task_id, display_order, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("can't load task folders: %w", err)
	}
	out := make(map[int][]int, len(ids))
	for _, r := range rows {
		out[r.TaskID] = append(out[r.TaskID], r.FolderID)
	}
	return out, nil
}

// SetTaskFolders replaces the library folders attached to a task. Only this writes task_folder:
// UpdateTask replaces the card content wholesale and never touches it. sql.ErrNoRows when the task
// does not exist; a folder id that names no folder surfaces as a foreign-key violation. Duplicates
// and non-positive ids are dropped, first occurrence wins (as file_ids).
func (s *Store) SetTaskFolders(ctx context.Context, taskID int, folderIDs []int) error {
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		// The row lock serialises two concurrent replaces of one card's folders.
		exists, err := storeutil.QueryCountNamed(ctx, rep.DB(),
			`SELECT COUNT(*) FROM task WHERE id = :id FOR UPDATE`, map[string]any{"id": taskID})
		if err != nil {
			return fmt.Errorf("failed to check task existence: %w", err)
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		if err := storeutil.ExecNamed(ctx, rep.DB(),
			`DELETE FROM task_folder WHERE task_id = :id`, map[string]any{"id": taskID}); err != nil {
			return fmt.Errorf("failed to clear task folders: %w", err)
		}
		seen := make(map[int]struct{}, len(folderIDs))
		rows := make([]map[string]any, 0, len(folderIDs))
		for _, fid := range folderIDs {
			if fid <= 0 {
				continue
			}
			if _, ok := seen[fid]; ok {
				continue
			}
			seen[fid] = struct{}{}
			rows = append(rows, map[string]any{
				"task_id":       taskID,
				"folder_id":     fid,
				"display_order": len(rows),
			})
		}
		if len(rows) == 0 {
			return nil
		}
		if err := storeutil.BulkInsert(ctx, rep.DB(), "task_folder", rows); err != nil {
			return fmt.Errorf("failed to insert task folders: %w", err)
		}
		return nil
	})
}

type taskLabelRow struct {
	TaskID int    `db:"task_id"`
	Label  string `db:"label"`
}

func (s *Store) labelsByTaskIds(ctx context.Context, ids []int) (map[int][]string, error) {
	if len(ids) == 0 {
		return map[int][]string{}, nil
	}
	rows, err := storeutil.QueryListNamed[taskLabelRow](ctx, s.DB, `
		SELECT task_id, label
		FROM task_label
		WHERE task_id IN (:ids)
		ORDER BY task_id, display_order`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("can't load task labels: %w", err)
	}
	out := make(map[int][]string, len(ids))
	for _, r := range rows {
		out[r.TaskID] = append(out[r.TaskID], r.Label)
	}
	return out, nil
}

type taskMediaRow struct {
	TaskID int `db:"task_id"`
	// Annotations в БД лежит JSON-колонкой; наружу отдаётся разобранным списком. NULL = строка
	// записана до 0313.
	//
	// ЧИТАЕТСЯ ПОД ПСЕВДОНИМОМ, а не своим именем: запрос тянет `m.*`, а хендл стора — Unsafe(),
	// поэтому появись у media когда-нибудь своя колонка `annotations`, коллизия НЕ дала бы ошибки
	// скана — обе легли бы в это поле, победила бы media, чтение молча отдало бы «указаний нет», и
	// ближайшее сохранение полной заменой записало бы [].
	Annotations []byte `db:"task_annotations"`
	entity.MediaFull
}

// mediaByTaskIds returns both halves of a card's attachments: the resolved media
// and the annotations drawn on them. One query, because they are one row —
// splitting them would let the two orders drift.
func (s *Store) mediaByTaskIds(ctx context.Context, ids []int) (map[int][]entity.MediaFull, map[int][]entity.TaskMediaAnnotations, error) {
	if len(ids) == 0 {
		return map[int][]entity.MediaFull{}, map[int][]entity.TaskMediaAnnotations{}, nil
	}
	rows, err := storeutil.QueryListNamed[taskMediaRow](ctx, s.DB, `
		SELECT tm.task_id, tm.annotations AS task_annotations, m.*
		FROM task_media tm
		JOIN media m ON m.id = tm.media_id
		WHERE tm.task_id IN (:ids)
		ORDER BY tm.task_id, tm.display_order, tm.id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, nil, fmt.Errorf("can't load task media: %w", err)
	}
	media := make(map[int][]entity.MediaFull, len(ids))
	// Порядок наборов — порядок картинок (display_order, добитый id: display_order в task_media не
	// уникален, и без добивки две картинки с одинаковой позицией менялись бы местами от чтения к
	// чтению). Круговой рейс клиента обязан быть стабильным.
	anns := make(map[int][]entity.TaskMediaAnnotations, len(ids))
	// НАБОРЫ СХЛОПЫВАЮТСЯ ПО media_id, первый выигрывает. У task_media нет UNIQUE (task_id,
	// media_id) — ретроактивный UNIQUE на живых данных ронял бы старт прода, — поэтому дублирующая
	// строка возможна, и отдать по ней два набора с одним id значило бы вернуть клиенту то, что он
	// не сможет прислать обратно. Симметрично молчаливому дедупу на входе (см. dto).
	seen := make(map[int]map[int]bool, len(ids))
	for _, r := range rows {
		media[r.TaskID] = append(media[r.TaskID], r.MediaFull)
		list := decodeTaskMediaAnnotations(r.TaskID, r.MediaFull.Id, r.Annotations)
		// Пустой набор не едет вовсе: «на этой картинке ничего не нарисовано» — это отсутствие
		// набора, и возить пустоту на каждую картинку каждой карточки доски незачем.
		if len(list) == 0 {
			continue
		}
		if seen[r.TaskID] == nil {
			seen[r.TaskID] = make(map[int]bool, len(rows))
		}
		if seen[r.TaskID][r.MediaFull.Id] {
			continue
		}
		seen[r.TaskID][r.MediaFull.Id] = true
		anns[r.TaskID] = append(anns[r.TaskID], entity.TaskMediaAnnotations{
			MediaId:     r.MediaFull.Id,
			Annotations: list,
		})
	}
	return media, anns, nil
}

// decodeTaskMediaAnnotations разбирает JSON-колонку указаний одной картинки.
//
// Битый JSON — это испорченная строка, а не повод уронить чтение всей доски: картинка вернётся без
// указаний, и это видно, в отличие от пятисотки (то же решение, что у снимков шага сборки, 0308).
// Пусто/NULL = строка записана до 0313: указаний никто не рисовал.
func decodeTaskMediaAnnotations(taskID, mediaID int, raw []byte) []entity.TechCardAnnotation {
	if len(raw) == 0 {
		return nil
	}
	var out []entity.TechCardAnnotation
	if err := json.Unmarshal(raw, &out); err != nil {
		slog.Default().Error("task media: broken annotations json",
			slog.Int("task_id", taskID), slog.Int("media_id", mediaID),
			slog.String("err", err.Error()))
		return nil
	}
	return out
}

func (s *Store) checklistByTaskIds(ctx context.Context, ids []int) (map[int][]entity.TaskChecklistItem, error) {
	if len(ids) == 0 {
		return map[int][]entity.TaskChecklistItem{}, nil
	}
	rows, err := storeutil.QueryListNamed[entity.TaskChecklistItem](ctx, s.DB, `
		SELECT id, task_id, content, is_done, position, created_at
		FROM task_checklist_item
		WHERE task_id IN (:ids)
		ORDER BY task_id, position, id`, map[string]any{"ids": ids})
	if err != nil {
		return nil, fmt.Errorf("can't load task checklist: %w", err)
	}
	out := make(map[int][]entity.TaskChecklistItem, len(ids))
	for i := range rows {
		out[rows[i].TaskId] = append(out[rows[i].TaskId], rows[i])
	}
	return out, nil
}

// bareBoardNumberQuery returns the number of a query made only of digits (no leading #, which keeps
// meaning "task id"), or 0.
func bareBoardNumberQuery(raw string) int {
	q := strings.TrimSpace(raw)
	if q == "" || !isASCIIDigits(q) {
		return 0
	}
	n, err := strconv.ParseInt(q, 10, 32)
	if err != nil || n <= 0 {
		return 0
	}
	return int(n)
}
