package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// A template keeps the whole tree (subtasks at two levels, checklists, people, priority, labels,
// description) with dates as day offsets; a copy rebuilds it on another board shifted to a new day 0,
// checklist undone, all in one column; the same name replaces; delete leaves the copies.
func TestTaskTemplateSaveCopyReplaceDelete(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	suffix := time.Now().UTC().UnixNano()
	src, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("tpl-src-%d", suffix), "", "tpl-test")
	require.NoError(t, err)
	dst, err := s.Tasks().AddTaskBoard(ctx, fmt.Sprintf("tpl-dst-%d", suffix), "", "tpl-test")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE board_id IN (?, ?)`, src, dst)
		_ = s.Tasks().DeleteTaskBoard(context.Background(), src, 0)
		_ = s.Tasks().DeleteTaskBoard(context.Background(), dst, 0)
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task_template WHERE created_by = 'tpl-test'`)
	})

	add := func(title string, parent int, due *time.Time, insert entity.TaskInsert) int {
		t.Helper()
		insert.Title = title
		if insert.Priority == "" {
			insert.Priority = entity.TaskPriorityUnknown
		}
		if due != nil {
			insert.DueDate = sql.NullTime{Time: *due, Valid: true}
		}
		tk := &entity.Task{TaskInsert: insert, BoardRef: entity.TaskBoardRef{Id: src}, Status: entity.TaskStatusInProgress, CreatedBy: "tpl-test"}
		if parent > 0 {
			tk.ParentTaskId = sql.NullInt32{Int32: int32(parent), Valid: true}
		}
		id, err := s.Tasks().AddTask(ctx, tk)
		require.NoError(t, err)
		return id
	}

	day0 := entity.TaskDay0(time.Now())
	rootDue := day0.Add(10*24*time.Hour + 15*time.Hour) // day 10, 15:00 UTC
	childDue := day0.Add(3 * 24 * time.Hour)
	root := add("new garment", 0, &rootDue, entity.TaskInsert{
		Description: sql.NullString{String: "## brief\nsketch → pattern", Valid: true},
		Priority:    entity.TaskPriorityHigh,
		Labels:      []string{"ss27"},
		Assignees:   []string{"anna", "oleg"},
	})
	pattern := add("pattern", root, &childDue, entity.TaskInsert{Assignees: []string{"oleg"}})
	add("grading", pattern, nil, entity.TaskInsert{Priority: entity.TaskPriorityLow})
	archived := add("old step", root, nil, entity.TaskInsert{})
	require.NoError(t, s.Tasks().ArchiveTask(ctx, archived))
	c1, err := s.Tasks().AddTaskChecklistItem(ctx, root, "fabric")
	require.NoError(t, err)
	require.NoError(t, s.Tasks().SetTaskChecklistItemDone(ctx, c1, true))
	_, err = s.Tasks().AddTaskChecklistItem(ctx, root, "trims")
	require.NoError(t, err)
	_, err = s.Tasks().AddTaskChecklistItem(ctx, pattern, "first cut")
	require.NoError(t, err)

	name := fmt.Sprintf("New Garment %d", suffix)
	sum, replaced, err := s.Tasks().SaveTaskTemplate(ctx, root, name, "tpl-test")
	require.NoError(t, err)
	require.False(t, replaced)
	require.Equal(t, "new garment", sum.Title)
	require.Equal(t, 3, sum.TaskCount, "archived subtask stays out")
	require.Equal(t, 3, sum.ChecklistCount)
	require.Equal(t, []string{"anna", "oleg"}, sum.Assignees)
	require.Equal(t, 10, sum.SpanDays)

	list, err := s.Tasks().ListTaskTemplates(ctx)
	require.NoError(t, err)
	found := false
	for _, x := range list {
		found = found || x.Id == sum.Id
	}
	require.True(t, found)

	// Copy onto the other board with day 0 = 2027-03-01.
	start := time.Date(2027, 3, 1, 18, 30, 0, 0, time.UTC)
	ids, err := s.Tasks().CreateTaskFromTemplate(ctx, entity.TaskTemplateCopy{
		TemplateId: sum.Id, Board: entity.TaskBoardRef{Id: dst}, Status: entity.TaskStatusTodo,
		StartDay: start, Title: "jacket 07", CreatedBy: "tpl-test",
	})
	require.NoError(t, err)
	require.Len(t, ids, 3)

	newRoot, err := s.Tasks().GetTaskById(ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, "jacket 07", newRoot.Title)
	require.Equal(t, dst, newRoot.BoardId)
	require.Equal(t, entity.TaskStatusTodo, newRoot.Status)
	require.Equal(t, entity.TaskPriorityHigh, newRoot.Priority)
	require.Equal(t, "## brief\nsketch → pattern", newRoot.Description.String)
	require.Equal(t, []string{"ss27"}, newRoot.Labels)
	require.Equal(t, []string{"anna", "oleg"}, newRoot.Assignees)
	require.False(t, newRoot.ParentTaskId.Valid)
	require.True(t, newRoot.DueDate.Valid)
	require.True(t, newRoot.DueDate.Time.UTC().Equal(time.Date(2027, 3, 11, 15, 0, 0, 0, time.UTC)), newRoot.DueDate.Time)
	var items []string
	for _, c := range newRoot.Checklist {
		require.False(t, c.IsDone)
		items = append(items, c.Content)
	}
	require.Equal(t, []string{"fabric", "trims"}, items)

	newPattern, err := s.Tasks().GetTaskById(ctx, ids[1])
	require.NoError(t, err)
	require.Equal(t, "pattern", newPattern.Title)
	require.Equal(t, int32(ids[0]), newPattern.ParentTaskId.Int32)
	require.True(t, newPattern.DueDate.Time.UTC().Equal(time.Date(2027, 3, 4, 0, 0, 0, 0, time.UTC)))
	require.Len(t, newPattern.Checklist, 1)

	newGrading, err := s.Tasks().GetTaskById(ctx, ids[2])
	require.NoError(t, err)
	require.Equal(t, int32(ids[1]), newGrading.ParentTaskId.Int32)
	require.False(t, newGrading.DueDate.Valid)
	require.Equal(t, entity.TaskPriorityLow, newGrading.Priority)

	// The source is untouched.
	srcRoot, err := s.Tasks().GetTaskById(ctx, root)
	require.NoError(t, err)
	require.Equal(t, src, srcRoot.BoardId)

	// Same name in another case replaces; the new tree is just the pattern subtree.
	again, replaced, err := s.Tasks().SaveTaskTemplate(ctx, pattern, " new garment "+fmt.Sprint(suffix)+" ", "tpl-test")
	require.NoError(t, err)
	require.True(t, replaced)
	require.Equal(t, sum.Id, again.Id)
	require.Equal(t, 2, again.TaskCount)

	// Unknown board: nothing is created.
	before := countTasks(ctx, t, s, dst)
	_, err = s.Tasks().CreateTaskFromTemplate(ctx, entity.TaskTemplateCopy{
		TemplateId: sum.Id, Board: entity.TaskBoardRef{Id: 999999999}, Status: entity.TaskStatusTodo, StartDay: start, CreatedBy: "tpl-test",
	})
	require.ErrorIs(t, err, entity.ErrTaskBoardNotFound)
	require.Equal(t, before, countTasks(ctx, t, s, dst))

	require.NoError(t, s.Tasks().DeleteTaskTemplate(ctx, sum.Id))
	require.ErrorIs(t, s.Tasks().DeleteTaskTemplate(ctx, sum.Id), sql.ErrNoRows)
	_, err = s.Tasks().CreateTaskFromTemplate(ctx, entity.TaskTemplateCopy{
		TemplateId: sum.Id, Board: entity.TaskBoardRef{Id: dst}, Status: entity.TaskStatusTodo, StartDay: start, CreatedBy: "tpl-test",
	})
	require.ErrorIs(t, err, sql.ErrNoRows)
	// The copies outlive the template.
	_, err = s.Tasks().GetTaskById(ctx, ids[0])
	require.NoError(t, err)

	// An archived root can't be saved; a missing one is ErrNoRows.
	_, _, err = s.Tasks().SaveTaskTemplate(ctx, archived, name+"-x", "tpl-test")
	require.ErrorIs(t, err, entity.ErrTaskTemplateEmpty)
	_, _, err = s.Tasks().SaveTaskTemplate(ctx, 999999999, name+"-y", "tpl-test")
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func countTasks(ctx context.Context, t *testing.T, s *MYSQLStore, board int) int {
	t.Helper()
	var ids []int
	require.NoError(t, s.DB().SelectContext(ctx, &ids, `SELECT id FROM task WHERE board_id = ?`, board))
	sort.Ints(ids)
	return len(ids)
}
