package task

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

type taskPreviewRow struct {
	Title       string         `db:"title"`
	Status      string         `db:"status"`
	DueDate     sql.NullTime   `db:"due_date"`
	BoardId     int            `db:"board_id"`
	BoardNumber sql.NullInt32  `db:"board_number"`
	BoardName   sql.NullString `db:"board_name"`
}

// GetTaskPreview reads the link-preview fields of the task a ref names: a ticker ("LEK-67", any
// case, old board keys too) or a bare record id ("123", the pre-ticker address). sql.ErrNoRows when
// the ref is malformed or names no task.
func (s *Store) GetTaskPreview(ctx context.Context, ref string) (entity.TaskPreview, error) {
	ref = strings.TrimSpace(ref)
	var id int
	if n, err := strconv.Atoi(ref); err == nil {
		if n <= 0 {
			return entity.TaskPreview{}, sql.ErrNoRows
		}
		id = n
	} else {
		tid, err := s.GetTaskIdByTicker(ctx, ref)
		if err != nil {
			return entity.TaskPreview{}, err
		}
		id = tid
	}
	rows, err := storeutil.QueryListNamed[taskPreviewRow](ctx, s.DB, `
		SELECT t.title, t.status, t.due_date, t.board_id, t.board_number, b.name AS board_name
		FROM task t LEFT JOIN task_board b ON b.id = t.board_id
		WHERE t.id = :id`, map[string]any{"id": id})
	if err != nil {
		return entity.TaskPreview{}, fmt.Errorf("can't get task preview: %w", err)
	}
	if len(rows) == 0 {
		return entity.TaskPreview{}, sql.ErrNoRows
	}
	r := rows[0]
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return entity.TaskPreview{}, fmt.Errorf("can't get task preview: %w", err)
	}
	return entity.TaskPreview{
		Ticker:    FormatTaskTicker(tickers[r.BoardId], r.BoardNumber),
		Title:     r.Title,
		BoardName: r.BoardName.String,
		Status:    entity.TaskStatus(r.Status),
		DueDate:   r.DueDate,
	}, nil
}
