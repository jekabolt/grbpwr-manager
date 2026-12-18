package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// Task templates (0512). A template is a task tree frozen as JSON in task_template.tree, not tasks
// on a hidden board: every cross-board read (my work, search, mentions, calendar, reminders, the
// inbox, the MCP list) would otherwise have to learn to skip that board, and template dates would be
// absolute days instead of offsets.

type taskTemplateRow struct {
	Id        int       `db:"id"`
	Name      string    `db:"name"`
	Tree      []byte    `db:"tree"`
	CreatedBy string    `db:"created_by"`
	CreatedAt time.Time `db:"created_at"`
	UpdatedAt time.Time `db:"updated_at"`
}

func (r taskTemplateRow) summary() (entity.TaskTemplateSummary, error) {
	var root entity.TaskTemplateNode
	if err := json.Unmarshal(r.Tree, &root); err != nil {
		return entity.TaskTemplateSummary{}, fmt.Errorf("task template %d: bad tree: %w", r.Id, err)
	}
	title, tasks, checklist, assignees, span := entity.SummarizeTaskTemplate(&root)
	return entity.TaskTemplateSummary{
		Id: r.Id, Name: r.Name, Title: title, TaskCount: tasks, ChecklistCount: checklist,
		Assignees: assignees, SpanDays: span, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}, nil
}

type templateTaskRow struct {
	Id          int                 `db:"id"`
	Title       string              `db:"title"`
	Description sql.NullString      `db:"description"`
	Priority    entity.TaskPriority `db:"priority"`
	DueDate     sql.NullTime        `db:"due_date"`
	StartDate   sql.NullTime        `db:"start_date"`
	CreatedAt   time.Time           `db:"created_at"`
}

// TaskTemplateTree reads the active tree under rootID (archived subtasks are left out) as a template
// node with dates as offsets from the root's day 0. sql.ErrNoRows when the root is missing;
// entity.ErrTaskTemplateEmpty when it is archived; entity.ErrTaskTemplateTooBig past the caps.
func (s *Store) TaskTemplateTree(ctx context.Context, rootID int) (*entity.TaskTemplateNode, error) {
	const cols = `id, title, description, priority, due_date, start_date, created_at`
	root, err := storeutil.QueryNamedOne[templateTaskRow](ctx, s.DB,
		`SELECT `+cols+` FROM task WHERE id = :id`, map[string]any{"id": rootID})
	if err != nil {
		return nil, err
	}
	archived, err := storeutil.QueryCountNamed(ctx, s.DB,
		`SELECT COUNT(*) FROM task WHERE id = :id AND archived_at IS NOT NULL`, map[string]any{"id": rootID})
	if err != nil {
		return nil, fmt.Errorf("can't read task: %w", err)
	}
	if archived > 0 {
		return nil, entity.ErrTaskTemplateEmpty
	}
	day0 := entity.TaskDay0(root.CreatedAt)
	offset := func(t sql.NullTime) *int64 {
		if !t.Valid {
			return nil
		}
		v := int64(t.Time.Sub(day0) / time.Second)
		return &v
	}
	toNode := func(r templateTaskRow) *entity.TaskTemplateNode {
		p := r.Priority
		if p == entity.TaskPriorityUnknown {
			p = ""
		}
		return &entity.TaskTemplateNode{
			Title: r.Title, Description: r.Description.String, Priority: p,
			DueOffsetSec: offset(r.DueDate), StartOffsetSec: offset(r.StartDate),
		}
	}

	nodes := map[int]*entity.TaskTemplateNode{root.Id: toNode(root)}
	ids := []int{root.Id}
	level := []int{root.Id}
	for depth := 1; len(level) > 0; depth++ {
		children, err := storeutil.QueryListNamed[struct {
			templateTaskRow
			ParentId int `db:"parent_task_id"`
		}](ctx, s.DB, `SELECT `+cols+`, parent_task_id FROM task
			WHERE parent_task_id IN (:ids) AND archived_at IS NULL ORDER BY id`, map[string]any{"ids": level})
		if err != nil {
			return nil, fmt.Errorf("can't read subtasks: %w", err)
		}
		if len(children) > 0 && depth >= entity.TaskTemplateMaxDepth {
			return nil, entity.ErrTaskTemplateTooBig
		}
		level = level[:0:0]
		for _, c := range children {
			if _, dup := nodes[c.Id]; dup { // a parent cycle in bad data: stop, do not loop
				continue
			}
			n := toNode(c.templateTaskRow)
			nodes[c.Id] = n
			nodes[c.ParentId].Children = append(nodes[c.ParentId].Children, n)
			ids = append(ids, c.Id)
			level = append(level, c.Id)
		}
		if len(ids) > entity.TaskTemplateMaxNodes {
			return nil, entity.ErrTaskTemplateTooBig
		}
	}

	labels, err := s.labelsByTaskIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	assignees, err := s.assigneesByTaskIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	checklist, err := s.checklistByTaskIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id, n := range nodes {
		n.Labels = labels[id]
		n.Assignees = assignees[id]
		for _, item := range checklist[id] {
			n.Checklist = append(n.Checklist, item.Content)
		}
	}
	return nodes[root.Id], nil
}

// SaveTaskTemplate stores the tree under rootID as the template `name`; an existing name
// (case-insensitively) is overwritten. Returns the template and whether a template was replaced.
func (s *Store) SaveTaskTemplate(ctx context.Context, rootID int, name, savedBy string) (*entity.TaskTemplateSummary, bool, error) {
	name = strings.TrimSpace(name)
	tree, err := s.TaskTemplateTree(ctx, rootID)
	if err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		return nil, false, fmt.Errorf("can't encode task template: %w", err)
	}
	var (
		id       int
		replaced bool
	)
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		existing, err := storeutil.QueryListNamed[struct {
			Id int `db:"id"`
		}](ctx, rep.DB(), `SELECT id FROM task_template WHERE name = :name FOR UPDATE`, map[string]any{"name": name})
		if err != nil {
			return fmt.Errorf("can't look up task template: %w", err)
		}
		params := map[string]any{"name": name, "tree": string(raw), "by": savedBy}
		if len(existing) > 0 {
			id, replaced = existing[0].Id, true
			params["id"] = id
			return storeutil.ExecNamed(ctx, rep.DB(),
				`UPDATE task_template SET name = :name, tree = :tree, created_by = :by, updated_at = CURRENT_TIMESTAMP WHERE id = :id`, params)
		}
		id, err = storeutil.ExecNamedLastId(ctx, rep.DB(),
			`INSERT INTO task_template (name, tree, created_by) VALUES (:name, :tree, :by)`, params)
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("can't save task template: %w", err)
	}
	row, err := s.taskTemplateRow(ctx, id)
	if err != nil {
		return nil, false, err
	}
	sum, err := row.summary()
	if err != nil {
		return nil, false, err
	}
	return &sum, replaced, nil
}

func (s *Store) taskTemplateRow(ctx context.Context, id int) (taskTemplateRow, error) {
	return storeutil.QueryNamedOne[taskTemplateRow](ctx, s.DB,
		`SELECT id, name, tree, created_by, created_at, updated_at FROM task_template WHERE id = :id`,
		map[string]any{"id": id})
}

// ListTaskTemplates returns every template by name.
func (s *Store) ListTaskTemplates(ctx context.Context) ([]entity.TaskTemplateSummary, error) {
	rows, err := storeutil.QueryListNamed[taskTemplateRow](ctx, s.DB,
		`SELECT id, name, tree, created_by, created_at, updated_at FROM task_template ORDER BY name, id`, nil)
	if err != nil {
		return nil, fmt.Errorf("can't list task templates: %w", err)
	}
	out := make([]entity.TaskTemplateSummary, 0, len(rows))
	for _, r := range rows {
		sum, err := r.summary()
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, nil
}

// DeleteTaskTemplate deletes a template. sql.ErrNoRows when there was none.
func (s *Store) DeleteTaskTemplate(ctx context.Context, id int) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM task_template WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("can't delete task template: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CreateTaskFromTemplate copies a template's tree onto c.Board in one transaction: every task lands
// in c.Status, each with its subtasks under it, checklists undone, dates shifted to c.StartDay's
// day 0. Returns the ids of the created tasks, root first. sql.ErrNoRows when the template is gone.
func (s *Store) CreateTaskFromTemplate(ctx context.Context, c entity.TaskTemplateCopy) ([]int, error) {
	row, err := s.taskTemplateRow(ctx, c.TemplateId)
	if err != nil {
		return nil, err
	}
	var root entity.TaskTemplateNode
	if err := json.Unmarshal(row.Tree, &root); err != nil {
		return nil, fmt.Errorf("task template %d: bad tree: %w", row.Id, err)
	}
	if t := strings.TrimSpace(c.Title); t != "" {
		root.Title = t
	}
	day0 := entity.TaskDay0(c.StartDay)
	at := func(off *int64) sql.NullTime {
		if off == nil {
			return sql.NullTime{}
		}
		return sql.NullTime{Time: day0.Add(time.Duration(*off) * time.Second), Valid: true}
	}
	var ids []int
	err = s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		tasks := rep.Tasks()
		var add func(n *entity.TaskTemplateNode, parent int) error
		add = func(n *entity.TaskTemplateNode, parent int) error {
			p := n.Priority
			if p == "" {
				p = entity.TaskPriorityUnknown
			}
			t := &entity.Task{
				TaskInsert: entity.TaskInsert{
					Title:     n.Title,
					Priority:  p,
					Labels:    n.Labels,
					Assignees: n.Assignees,
					DueDate:   at(n.DueOffsetSec),
					StartDate: at(n.StartOffsetSec),
				},
				BoardRef:  c.Board,
				Status:    c.Status,
				CreatedBy: c.CreatedBy,
			}
			if n.Description != "" {
				t.Description = sql.NullString{String: n.Description, Valid: true}
			}
			if parent > 0 {
				t.ParentTaskId = sql.NullInt32{Int32: int32(parent), Valid: true}
			}
			id, err := tasks.AddTask(ctx, t)
			if err != nil {
				return err
			}
			ids = append(ids, id)
			for _, item := range n.Checklist {
				if _, err := tasks.AddTaskChecklistItem(ctx, id, item); err != nil {
					return err
				}
			}
			for _, ch := range n.Children {
				if err := add(ch, id); err != nil {
					return err
				}
			}
			return nil
		}
		return add(&root, 0)
	})
	if err != nil {
		if errors.Is(err, entity.ErrTaskBoardNotFound) {
			return nil, entity.ErrTaskBoardNotFound
		}
		return nil, fmt.Errorf("can't create tasks from template: %w", err)
	}
	return ids, nil
}
