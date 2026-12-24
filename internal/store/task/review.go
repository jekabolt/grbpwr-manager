package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// Keep identity on the admins FK. A deleted account cannot reclaim its reviews by name.
const reviewQuery = `SELECT r.task_id,r.attempt,CONCAT(b.ticker,'-',t.board_number) AS ticker,
 COALESCE(a.username,'') AS reviewer,COALESCE(d.username,'') AS developer,
 r.result,r.revision,r.report,r.feedback,r.updated_at
 FROM task_review r JOIN task t ON t.id=r.task_id JOIN task_board b ON b.id=t.board_id
 LEFT JOIN admins a ON a.id=r.reviewer_id AND a.disabled=FALSE
 LEFT JOIN admins d ON d.id=r.developer_id AND d.disabled=FALSE
 WHERE t.archived_at IS NULL`

func (s *Store) ListTaskReviews(ctx context.Context, taskID, limit, offset int) ([]entity.TaskReview, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	return storeutil.QueryListNamed[entity.TaskReview](ctx, s.DB, reviewQuery+`
 AND (:task=0 OR r.task_id=:task)
 AND NOT EXISTS (SELECT 1 FROM task_review newer WHERE newer.task_id=r.task_id AND newer.attempt>r.attempt)
 ORDER BY r.updated_at DESC,r.id DESC LIMIT :lim OFFSET :off`, map[string]any{"task": taskID, "lim": limit, "off": offset})
}

func reviewLock(ctx context.Context, db dependency.DB, id int) (entity.TaskReview, string, error) {
	type state struct {
		Status string `db:"status"`
		Ticker string `db:"ticker"`
	}
	p := map[string]any{"id": id}
	task, err := storeutil.QueryNamedOne[state](ctx, db, `SELECT t.status, COALESCE(CONCAT(b.ticker,'-',t.board_number),'') AS ticker
 FROM task t JOIN task_board b ON b.id=t.board_id WHERE t.id=:id AND t.archived_at IS NULL FOR UPDATE`, p)
	if err != nil {
		return entity.TaskReview{}, "", err
	}
	r, err := storeutil.QueryNamedOne[entity.TaskReview](ctx, db, reviewQuery+" AND r.task_id=:id ORDER BY r.attempt DESC LIMIT 1", p)
	if errors.Is(err, sql.ErrNoRows) {
		return entity.TaskReview{TaskID: id, Ticker: task.Ticker}, task.Status, nil
	}
	return r, task.Status, err
}

// One inbox event for the intended recipient. A review is not an ordinary comment broadcast.
func reviewComment(ctx context.Context, db dependency.DB, id int, author, recipient, body string) (int, error) {
	cid, err := storeutil.ExecNamedLastId(ctx, db, `INSERT INTO task_comment (task_id,author,author_id,body)
 VALUES (:id,:author,(SELECT a.id FROM admins a WHERE a.username=:author AND a.disabled=FALSE),:body)`,
		map[string]any{"id": id, "author": author, "body": body})
	if err != nil {
		return 0, err
	}
	eid, err := insertEvent(ctx, db, eventIn{TaskId: id, Kind: entity.TaskEventComment, Actor: author, To: body, CommentId: cid})
	if err != nil {
		return 0, err
	}
	return cid, notify(ctx, db, eid, []string{recipient}, author)
}

func canResubmit(previous entity.TaskReview, next string) bool {
	if previous.Attempt == 0 {
		return true
	}
	if previous.Revision == "manual" || next == "manual" {
		return previous.Revision == next
	}
	// A cancelled handoff may need a different reviewer on the same build.
	// A failed test needs a fresh build. Never lose a known component.
	if previous.Revision == next {
		return previous.Result == "superseded"
	}
	for part := range strings.SplitSeq(previous.Revision, ",") {
		repo, _, ok := strings.Cut(part, "@")
		if !ok || !strings.Contains(","+next, ","+repo+"@") {
			return false
		}
	}
	return true
}

func supersedeReview(ctx context.Context, db dependency.DB, id int) error {
	return storeutil.ExecNamed(ctx, db, `UPDATE task_review SET result='superseded'
  WHERE task_id=:id AND result IN ('passed','pending')`, map[string]any{"id": id})
}

func (s *Store) SubmitTaskReview(ctx context.Context, r entity.TaskReview) (*entity.TaskReview, error) {
	var out entity.TaskReview
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		latest, column, err := reviewLock(ctx, db, r.TaskID)
		if err != nil {
			return err
		}
		if latest.Ticker != r.Ticker || r.Ticker == "" {
			return entity.ErrReviewConflict
		}
		if latest.Attempt == r.Attempt+1 && latest.Reviewer == r.Reviewer && latest.Developer == r.Developer && latest.Revision == r.Revision && latest.Report == r.Report {
			out = latest
			return nil
		}
		if latest.Attempt != r.Attempt || latest.Result == "pending" || (column != "todo" && column != "in_progress") ||
			!canResubmit(latest, r.Revision) {
			return entity.ErrReviewConflict
		}
		p := map[string]any{"task": r.TaskID, "n": r.Attempt + 1, "reviewer": r.Reviewer, "developer": r.Developer, "report": r.Report, "revision": r.Revision}
		n, err := storeutil.QueryCountNamed(ctx, db, `SELECT COUNT(*) FROM admins a JOIN admins d ON a.id<>d.id
 JOIN task_assignee t ON t.task_id=:task AND t.username=d.username
 WHERE a.username=:reviewer AND d.username=:developer AND a.disabled=FALSE AND d.disabled=FALSE
 AND a.join_pending=FALSE AND d.join_pending=FALSE
 AND (a.is_super=TRUE OR EXISTS (SELECT 1 FROM admin_permission ap
 WHERE ap.admin_id=a.id AND ap.section='tasks' AND ap.access='write'))`, p)
		if err != nil {
			return err
		}
		if n != 1 {
			return entity.ErrReviewDenied
		}
		if err = storeutil.ExecNamed(ctx, db, `INSERT INTO task_review(task_id,attempt,reviewer_id,developer_id,result,revision,report,feedback)
 VALUES (:task,:n,(SELECT id FROM admins WHERE username=:reviewer),(SELECT id FROM admins WHERE username=:developer),'pending',:revision,:report,'')`, p); err != nil {
			return err
		}
		if err = moveTaskTx(ctx, rep, r.TaskID, entity.TaskBoardRef{}, entity.TaskStatusReview, 0, r.Developer); err != nil {
			return err
		}
		body := fmt.Sprintf("QA #%d · %s\n\n%s\n\nReply in this task with `/qa pass %d` or `/qa return %d reason`.", r.Attempt+1, r.Reviewer, r.Report, r.Attempt+1, r.Attempt+1)
		if _, err = reviewComment(ctx, db, r.TaskID, r.Developer, r.Reviewer, body); err != nil {
			return err
		}
		out, err = storeutil.QueryNamedOne[entity.TaskReview](ctx, db, reviewQuery+" AND r.task_id=:task AND r.attempt=:n", p)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("submit task review: %w", err)
	}
	return &out, nil
}

func (s *Store) DecideTaskReview(ctx context.Context, id, attempt int, actor, result, note string) (int, error) {
	var cid int
	if (result != "passed" && result != "returned") || (result == "returned" && note == "") {
		return 0, entity.ErrReviewConflict
	}
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		db := rep.DB()
		r, column, err := reviewLock(ctx, db, id)
		if err != nil {
			return err
		}
		if actor == "" || r.Reviewer != actor {
			return entity.ErrReviewDenied
		}
		if r.Attempt != attempt || r.Developer == "" {
			return entity.ErrReviewConflict
		}
		p := map[string]any{"task": id, "n": attempt, "developer": r.Developer}
		if r.Result == result && r.Feedback == note {
			cid, err = storeutil.QueryCountNamed(ctx, db, `SELECT decision_comment_id FROM task_review WHERE task_id=:task AND attempt=:n`, p)
			return err
		}
		if r.Result != "pending" || column != "review" {
			return entity.ErrReviewConflict
		}
		count, err := storeutil.QueryCountNamed(ctx, db, `SELECT COUNT(*) FROM task_assignee WHERE task_id=:task AND username=:developer`, p)
		if err != nil {
			return err
		}
		if count != 1 {
			return entity.ErrReviewConflict
		}
		body := fmt.Sprintf("QA #%d · %s", attempt, result)
		if note != "" {
			body += "\n\n" + note
		}
		cid, err = reviewComment(ctx, db, id, actor, r.Developer, body)
		if err != nil {
			return err
		}
		if result == "returned" {
			if err = moveTaskTx(ctx, rep, id, entity.TaskBoardRef{}, entity.TaskStatusInProgress, 0, actor); err != nil {
				return err
			}
		}
		p["cid"], p["note"], p["result"] = cid, note, result
		return storeutil.ExecNamed(ctx, db, `UPDATE task_review SET result=:result,feedback=:note,decision_comment_id=:cid WHERE task_id=:task AND attempt=:n`, p)
	})
	if err != nil {
		return 0, fmt.Errorf("decide task review: %w", err)
	}
	return cid, nil
}
