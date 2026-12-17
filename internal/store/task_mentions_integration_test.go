package store

import (
	"context"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/stretchr/testify/require"
)

// TestTaskMentions — @-mentions (0505): a repeat of (comment, person) is one row, a description may
// mention the same person again, the list is the person's own newest first with the task title,
// reading by id touches only the caller's rows, read-all clears the rest, and deleting the comment
// takes its mentions along.
func TestTaskMentions(t *testing.T) {
	taskRelationsGuard(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	s, err := NewForTest(ctx, *testCfg)
	require.NoError(t, err)

	ids := map[string]int{}
	addAdmin := func(u string) {
		_, _ = testDB.ExecContext(ctx, `DELETE FROM admins WHERE username = ?`, u)
		res, err := testDB.ExecContext(ctx, `INSERT INTO admins (username, password_hash) VALUES (?, 'x')`, u)
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		ids[u] = int(id)
		t.Cleanup(func() { _, _ = testDB.ExecContext(context.Background(), `DELETE FROM admins WHERE username = ?`, u) })
	}
	addAdmin("kmen_a")
	addAdmin("kmen_b")
	aID, bID := ids["kmen_a"], ids["kmen_b"]

	taskID := addRelationsTask(ctx, t, s, "task mentions", nil)
	desc, err := s.Tasks().TaskDescription(ctx, taskID)
	require.NoError(t, err)
	require.Equal(t, "", desc)

	commentID, err := s.Tasks().AddTaskComment(ctx, &entity.TaskCommentInsert{TaskId: taskID, Body: "@kmen_a @kmen_b"}, "kmen_author")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = testDB.ExecContext(context.Background(), `DELETE FROM task_mention WHERE task_id = ?`, taskID)
	})

	require.NoError(t, s.Tasks().AddTaskMentions(ctx, []entity.TaskMentionInsert{
		{TaskId: taskID, CommentId: commentID, MentionedId: aID, Mentioned: "kmen_a", Author: "kmen_author", Excerpt: "@kmen_a @kmen_b"},
		{TaskId: taskID, CommentId: commentID, MentionedId: aID, Mentioned: "kmen_a", Author: "kmen_author", Excerpt: "again"},
		{TaskId: taskID, CommentId: commentID, MentionedId: bID, Mentioned: "kmen_b", Author: "kmen_author", Excerpt: "@kmen_a @kmen_b"},
		{TaskId: taskID, MentionedId: aID, Mentioned: "kmen_a", Author: "kmen_author", Excerpt: "in the description"},
		// An unread description twin (overlapping autosaves) and a name nobody holds record nothing.
		{TaskId: taskID, MentionedId: aID, Mentioned: "kmen_a", Author: "kmen_author", Excerpt: "twin"},
		{TaskId: taskID, MentionedId: 0x7ffffff0, Mentioned: "kmen_nobody", Author: "kmen_author", Excerpt: "ghost"},
	}))

	ms, unread, err := s.Tasks().ListTaskMentions(ctx, "kmen_a", 0)
	require.NoError(t, err)
	require.Len(t, ms, 2)
	require.Equal(t, 2, unread)
	require.False(t, ms[0].CommentId.Valid, "newest first: the description mention")
	require.Equal(t, "task mentions", ms[0].TaskTitle)
	require.Equal(t, int32(commentID), ms[1].CommentId.Int32)
	require.Equal(t, "@kmen_a @kmen_b", ms[1].Excerpt)

	// kmen_b's row id passed by kmen_a changes nothing.
	bms, _, err := s.Tasks().ListTaskMentions(ctx, "kmen_b", 0)
	require.NoError(t, err)
	require.Len(t, bms, 1)
	left, err := s.Tasks().ReadTaskMentions(ctx, "kmen_a", []int{bms[0].Id, ms[1].Id}, false)
	require.NoError(t, err)
	require.Equal(t, 1, left)
	_, bUnread, err := s.Tasks().ListTaskMentions(ctx, "kmen_b", 0)
	require.NoError(t, err)
	require.Equal(t, 1, bUnread)

	left, err = s.Tasks().ReadTaskMentions(ctx, "kmen_a", nil, true)
	require.NoError(t, err)
	require.Equal(t, 0, left)
	ms, _, err = s.Tasks().ListTaskMentions(ctx, "kmen_a", 0)
	require.NoError(t, err)
	require.True(t, ms[0].ReadAt.Valid && ms[1].ReadAt.Valid)

	_, err = testDB.ExecContext(ctx, `DELETE FROM task_comment WHERE id = ?`, commentID)
	require.NoError(t, err)
	_, bUnread, err = s.Tasks().ListTaskMentions(ctx, "kmen_b", 0)
	require.NoError(t, err)
	require.Equal(t, 0, bUnread)
	ms, _, err = s.Tasks().ListTaskMentions(ctx, "kmen_a", 0)
	require.NoError(t, err)
	require.Len(t, ms, 1, "the description mention stays")

	// Read, a description may mention the person again.
	require.NoError(t, s.Tasks().AddTaskMentions(ctx, []entity.TaskMentionInsert{
		{TaskId: taskID, MentionedId: aID, Mentioned: "kmen_a", Author: "kmen_author", Excerpt: "again later"}}))
	_, unread, err = s.Tasks().ListTaskMentions(ctx, "kmen_a", 0)
	require.NoError(t, err)
	require.Equal(t, 1, unread)

	// The account goes, the name is taken by somebody new: the new person sees nothing of the old.
	_, err = testDB.ExecContext(ctx, `DELETE FROM admins WHERE username = 'kmen_a'`)
	require.NoError(t, err)
	addAdmin("kmen_a")
	ms, unread, err = s.Tasks().ListTaskMentions(ctx, "kmen_a", 0)
	require.NoError(t, err)
	require.Empty(t, ms)
	require.Equal(t, 0, unread)
}
