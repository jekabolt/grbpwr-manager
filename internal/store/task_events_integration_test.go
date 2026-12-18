package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// eventPeople creates three live admin accounts with unique names and removes them afterwards.
func eventPeople(ctx context.Context, t *testing.T) (string, string, string) {
	t.Helper()
	suffix := time.Now().UnixNano()
	names := []string{fmt.Sprintf("ev-alice-%d", suffix), fmt.Sprintf("ev-bob-%d", suffix), fmt.Sprintf("ev-carol-%d", suffix)}
	for _, n := range names {
		_, err := testDB.ExecContext(ctx, `INSERT INTO admins (username, password_hash) VALUES (?, 'x')`, n)
		require.NoError(t, err)
		name := n
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM admins WHERE username = ?`, name) })
	}
	return names[0], names[1], names[2]
}

func eventKinds(evs []entity.TaskEvent) []entity.TaskEventKind {
	out := make([]entity.TaskEventKind, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return out
}

func inboxKinds(items []entity.TaskInboxItem) map[entity.TaskInboxKind]int {
	out := map[entity.TaskInboxKind]int{}
	for _, it := range items {
		out[it.Kind]++
	}
	return out
}

// TestTaskEventsHistoryAndInbox walks one task through the changes the history and the inbox
// promise to show (0513): creation, assignee, due date, priority folding, comment fan-out to
// followers, a blocker closing, and read marks.
func TestTaskEventsHistoryAndInbox(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	alice, bob, carol := eventPeople(ctx, t)
	tasks := s.Tasks()

	add := func(title, by string, assignees []string) int {
		id, err := tasks.AddTask(ctx, &entity.Task{
			TaskInsert: entity.TaskInsert{Title: title, Assignees: assignees, Priority: entity.TaskPriorityUnknown},
			Board:      entity.TaskBoardDesign,
			Status:     entity.TaskStatusTodo,
			CreatedBy:  by,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM task WHERE id = ?`, id) })
		return id
	}

	// Alice creates a task for Bob: Bob is told, Alice (the actor) is not.
	blocker := add("blocker", alice, []string{bob})
	items, unread, err := tasks.ListTaskInbox(ctx, bob, 50)
	require.NoError(t, err)
	require.Equal(t, 1, unread)
	require.Equal(t, 1, inboxKinds(items)[entity.TaskInboxAssigned])
	_, aliceUnread, err := tasks.ListTaskInbox(ctx, alice, 50)
	require.NoError(t, err)
	require.Zero(t, aliceUnread)

	// Two quick priority edits by the same person fold into one line; the due date gets its own.
	due := sql.NullTime{Time: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), Valid: true}
	upd := func(p entity.TaskPriority) {
		require.NoError(t, tasks.UpdateTask(ctx, blocker, &entity.TaskInsert{
			Title: "blocker", Assignees: []string{bob}, Priority: p, DueDate: due,
		}, alice))
	}
	upd(entity.TaskPriorityHigh)
	upd(entity.TaskPriorityUrgent)

	evs, err := tasks.ListTaskEvents(ctx, blocker)
	require.NoError(t, err)
	kinds := eventKinds(evs)
	require.Contains(t, kinds, entity.TaskEventCreated)
	require.Contains(t, kinds, entity.TaskEventAssigneeAdded)
	require.Contains(t, kinds, entity.TaskEventDue)
	priorities := 0
	for _, e := range evs {
		if e.Kind == entity.TaskEventPriority {
			priorities++
			require.Equal(t, "", e.FromValue)
			require.Equal(t, "urgent", e.ToValue)
		}
		if e.Kind == entity.TaskEventDue {
			require.Equal(t, "2026-12-24", e.ToValue)
		}
	}
	require.Equal(t, 1, priorities, "same-person edits inside the window fold into one line")

	// Carol comments: Alice (author) and Bob (assignee) are told; the history leaves comments out.
	_, err = tasks.AddTaskComment(ctx, &entity.TaskCommentInsert{TaskId: blocker, Body: "looks  good"}, carol)
	require.NoError(t, err)
	items, _, err = tasks.ListTaskInbox(ctx, alice, 50)
	require.NoError(t, err)
	require.Equal(t, 1, inboxKinds(items)[entity.TaskInboxComment])
	require.Equal(t, "looks good", items[0].Excerpt)
	evs, err = tasks.ListTaskEvents(ctx, blocker)
	require.NoError(t, err)
	require.NotContains(t, eventKinds(evs), entity.TaskEventComment)

	// A task Carol follows is blocked by this one; closing the blocker tells Carol.
	blocked := add("blocked", carol, nil)
	require.NoError(t, tasks.AddTaskLink(ctx, blocker, blocked, entity.TaskLinkKindBlocks, alice))
	evs, err = tasks.ListTaskEvents(ctx, blocked)
	require.NoError(t, err)
	require.Contains(t, eventKinds(evs), entity.TaskEventLinkAdded)
	require.NoError(t, tasks.MoveTask(ctx, blocker, entity.TaskBoardRef{}, entity.TaskStatusDone, 0, bob))
	items, _, err = tasks.ListTaskInbox(ctx, carol, 50)
	require.NoError(t, err)
	require.Equal(t, 1, inboxKinds(items)[entity.TaskInboxBlockerDone])

	// Read marks: one task at a time, then everything.
	_, bobUnread, err := tasks.ListTaskInbox(ctx, bob, 50)
	require.NoError(t, err)
	require.Equal(t, 2, bobUnread) // assigned + carol's comment
	left, err := tasks.ReadTaskInboxForTask(ctx, bob, blocker)
	require.NoError(t, err)
	require.Zero(t, left)
	left, err = tasks.ReadTaskInbox(ctx, carol, nil, nil, true)
	require.NoError(t, err)
	require.Zero(t, left)
}
