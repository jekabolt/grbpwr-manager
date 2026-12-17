package task

import (
	"context"
	"fmt"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

const (
	defaultMentionLimit = 50
	maxMentionLimit     = 200
)

// TaskDescription returns a task's description ("" for NULL). sql.ErrNoRows (wrapped) when missing.
func (s *Store) TaskDescription(ctx context.Context, taskID int) (string, error) {
	type row struct {
		Description string `db:"description"`
	}
	r, err := storeutil.QueryNamedOne[row](ctx, s.DB,
		`SELECT COALESCE(description, '') AS description FROM task WHERE id = :id`, map[string]any{"id": taskID})
	if err != nil {
		return "", fmt.Errorf("can't read task description: %w", err)
	}
	return r.Description, nil
}

// AddTaskMentions records mentions in one transaction under the task's row lock. The person is the
// account id resolved at parse time; an account gone since records nothing. A comment mentions a person
// once (unique key; a repeat is a no-op). A description mention is skipped while the same person
// still has an unread description mention of this task: overlapping autosaves serialise on the lock
// and the second finds the first's row. A task deleted meanwhile records nothing.
func (s *Store) AddTaskMentions(ctx context.Context, ms []entity.TaskMentionInsert) error {
	if len(ms) == 0 {
		return nil
	}
	return s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		locked := map[int]bool{}
		for _, m := range ms {
			ok, seen := locked[m.TaskId]
			if !seen {
				n, err := storeutil.QueryCountNamed(ctx, rep.DB(),
					`SELECT COUNT(*) FROM task WHERE id = :id FOR UPDATE`, map[string]any{"id": m.TaskId})
				if err != nil {
					return fmt.Errorf("failed to lock task for mentions: %w", err)
				}
				ok = n > 0
				locked[m.TaskId] = ok
			}
			if !ok {
				continue
			}
			params := map[string]any{
				"taskId":      m.TaskId,
				"mentionedId": m.MentionedId,
				"author":      m.Author,
				"excerpt":     m.Excerpt,
			}
			var q string
			if m.CommentId > 0 {
				params["commentId"] = m.CommentId
				q = `
					INSERT INTO task_mention (task_id, comment_id, mentioned_id, mentioned, author, excerpt)
					SELECT :taskId, :commentId, a.id, a.username, :author, :excerpt
					FROM admins a WHERE a.id = :mentionedId
					ON DUPLICATE KEY UPDATE task_mention.id = task_mention.id`
			} else {
				q = `
					INSERT INTO task_mention (task_id, comment_id, mentioned_id, mentioned, author, excerpt)
					SELECT :taskId, NULL, a.id, a.username, :author, :excerpt
					FROM admins a
					WHERE a.id = :mentionedId
					  AND NOT EXISTS (
					    SELECT 1 FROM task_mention x
					    WHERE x.task_id = :taskId AND x.comment_id IS NULL
					      AND x.mentioned_id = a.id AND x.read_at IS NULL)`
			}
			if err := storeutil.ExecNamed(ctx, rep.DB(), q, params); err != nil {
				return fmt.Errorf("can't add task mention: %w", err)
			}
		}
		return nil
	})
}

// meID resolves the caller's live account; a username nobody holds has no mentions.
const meID = `(SELECT a.id FROM admins a WHERE a.username = :mentioned)`

// ListTaskMentions returns a person's mentions newest first (capped) and the count of all unread ones.
func (s *Store) ListTaskMentions(ctx context.Context, mentioned string, limit int) ([]entity.TaskMention, int, error) {
	if limit <= 0 {
		limit = defaultMentionLimit
	}
	if limit > maxMentionLimit {
		limit = maxMentionLimit
	}
	ms, err := storeutil.QueryListNamed[entity.TaskMention](ctx, s.DB, `
		SELECT m.id, m.task_id, t.title AS task_title, m.comment_id, m.mentioned, m.author, m.excerpt,
		       m.created_at, m.read_at
		FROM task_mention m
		JOIN task t ON t.id = m.task_id
		WHERE m.mentioned_id = `+meID+`
		ORDER BY m.id DESC
		LIMIT :limit`, map[string]any{"mentioned": mentioned, "limit": limit})
	if err != nil {
		return nil, 0, fmt.Errorf("can't list task mentions: %w", err)
	}
	unread, err := s.unreadMentions(ctx, mentioned)
	if err != nil {
		return nil, 0, err
	}
	return ms, unread, nil
}

// ReadTaskMentions marks a person's mentions read (the given ids, or all) and returns what stays unread.
// Ids of other people's mentions match nothing: the WHERE carries the person.
func (s *Store) ReadTaskMentions(ctx context.Context, mentioned string, ids []int, all bool) (int, error) {
	switch {
	case all:
		if err := storeutil.ExecNamed(ctx, s.DB,
			`UPDATE task_mention SET read_at = CURRENT_TIMESTAMP WHERE mentioned_id = `+meID+` AND read_at IS NULL`,
			map[string]any{"mentioned": mentioned}); err != nil {
			return 0, fmt.Errorf("can't read all task mentions: %w", err)
		}
	case len(ids) > 0:
		if err := storeutil.ExecNamed(ctx, s.DB,
			`UPDATE task_mention SET read_at = CURRENT_TIMESTAMP
			 WHERE mentioned_id = `+meID+` AND read_at IS NULL AND id IN (:ids)`,
			map[string]any{"mentioned": mentioned, "ids": ids}); err != nil {
			return 0, fmt.Errorf("can't read task mentions: %w", err)
		}
	}
	return s.unreadMentions(ctx, mentioned)
}

func (s *Store) unreadMentions(ctx context.Context, mentioned string) (int, error) {
	n, err := storeutil.QueryCountNamed(ctx, s.DB,
		`SELECT COUNT(*) FROM task_mention WHERE mentioned_id = `+meID+` AND read_at IS NULL`,
		map[string]any{"mentioned": mentioned})
	if err != nil {
		return 0, fmt.Errorf("can't count unread task mentions: %w", err)
	}
	return n, nil
}
