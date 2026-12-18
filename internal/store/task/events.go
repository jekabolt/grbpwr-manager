package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/store/storeutil"
)

// TASK EVENTS (0513). Every change of a task writes a task_event line inside the transaction of the
// change, and the people it concerns get a task_inbox row in the same transaction.
//
// FOLDING. The task page autosaves every second, so a title typed letter by letter or a due date
// clicked through three days would write a line per keystroke. A field line (title, priority, due,
// start) by the same person within eventFoldWindow of the previous line of that field folds into it:
// its to_value moves on, its from_value stays. A fold that lands back on from_value removes the line,
// because nothing changed. Assignees fold the same way: adding back a person removed a moment ago by
// the same hand removes the removal line instead of writing a second one.

const (
	eventFoldWindow = 10 * time.Minute
	eventValueRunes = 160
	defaultInbox    = 50
	maxInbox        = 200
)

type eventIn struct {
	TaskId    int
	Kind      entity.TaskEventKind
	Actor     string
	From, To  string
	RefTaskId int
	CommentId int
}

func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > eventValueRunes {
		r := []rune(s)
		s = string(r[:eventValueRunes]) + "…"
	}
	return s
}

func nullID(id int) any {
	if id > 0 {
		return id
	}
	return nil
}

// insertEvent writes one line and returns its id.
func insertEvent(ctx context.Context, db dependency.DB, e eventIn) (int, error) {
	id, err := storeutil.ExecNamedLastId(ctx, db, `
		INSERT INTO task_event (task_id, kind, actor, from_value, to_value, ref_task_id, comment_id)
		VALUES (:taskId, :kind, :actor, :from, :to, :ref, :comment)`,
		map[string]any{
			"taskId": e.TaskId, "kind": string(e.Kind), "actor": e.Actor,
			"from": clip(e.From), "to": clip(e.To), "ref": nullID(e.RefTaskId), "comment": nullID(e.CommentId),
		})
	if err != nil {
		return 0, fmt.Errorf("failed to insert task event: %w", err)
	}
	return id, nil
}

type lastEvent struct {
	Id        int       `db:"id"`
	Kind      string    `db:"kind"`
	Actor     string    `db:"actor"`
	FromValue string    `db:"from_value"`
	ToValue   string    `db:"to_value"`
	Recent    bool      `db:"recent"`
	UpdatedAt time.Time `db:"updated_at"`
}

// latestEvent is the newest line of the task among kinds (and, with value, whose to_value is value).
func latestEvent(ctx context.Context, db dependency.DB, taskID int, kinds []entity.TaskEventKind, value string) (*lastEvent, error) {
	ks := make([]string, 0, len(kinds))
	for _, k := range kinds {
		ks = append(ks, string(k))
	}
	q := `SELECT id, kind, actor, from_value, to_value, updated_at,
		       updated_at >= (CURRENT_TIMESTAMP - INTERVAL ` + fmt.Sprint(int(eventFoldWindow.Seconds())) + ` SECOND) AS recent
		FROM task_event WHERE task_id = :taskId AND kind IN (:kinds)`
	params := map[string]any{"taskId": taskID, "kinds": ks}
	if value != "" {
		q += ` AND to_value = :value`
		params["value"] = value
	}
	q += ` ORDER BY id DESC LIMIT 1`
	ev, err := storeutil.QueryNamedOne[lastEvent](ctx, db, q, params)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read last task event: %w", err)
	}
	return &ev, nil
}

func deleteEvent(ctx context.Context, db dependency.DB, id int) error {
	if err := storeutil.ExecNamed(ctx, db, `DELETE FROM task_event WHERE id = :id`, map[string]any{"id": id}); err != nil {
		return fmt.Errorf("failed to drop folded task event: %w", err)
	}
	return nil
}

// recordFieldChange writes (or folds) a field line: title, priority, due, start, board.
func recordFieldChange(ctx context.Context, db dependency.DB, e eventIn) error {
	e.From, e.To = clip(e.From), clip(e.To)
	if e.From == e.To {
		return nil
	}
	last, err := latestEvent(ctx, db, e.TaskId, []entity.TaskEventKind{e.Kind}, "")
	if err != nil {
		return err
	}
	if last != nil && last.Recent && last.Actor == e.Actor && last.ToValue == e.From {
		if last.FromValue == e.To {
			return deleteEvent(ctx, db, last.Id)
		}
		if err := storeutil.ExecNamed(ctx, db,
			`UPDATE task_event SET to_value = :to, updated_at = CURRENT_TIMESTAMP WHERE id = :id`,
			map[string]any{"to": e.To, "id": last.Id}); err != nil {
			return fmt.Errorf("failed to fold task event: %w", err)
		}
		return nil
	}
	_, err = insertEvent(ctx, db, e)
	return err
}

// recordAssigneeChanges writes added / removed lines for the difference and tells each newly assigned
// person (except the one who assigned them).
func recordAssigneeChanges(ctx context.Context, db dependency.DB, taskID int, before, after []string, actor string) error {
	has := func(list []string, name string) bool {
		return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, name) })
	}
	for _, name := range after {
		if has(before, name) {
			continue
		}
		if err := assigneeLine(ctx, db, taskID, name, actor, entity.TaskEventAssigneeAdded, entity.TaskEventAssigneeRemoved); err != nil {
			return err
		}
	}
	for _, name := range before {
		if has(after, name) {
			continue
		}
		if err := assigneeLine(ctx, db, taskID, name, actor, entity.TaskEventAssigneeRemoved, entity.TaskEventAssigneeAdded); err != nil {
			return err
		}
	}
	return nil
}

func assigneeLine(ctx context.Context, db dependency.DB, taskID int, name, actor string, kind, opposite entity.TaskEventKind) error {
	last, err := latestEvent(ctx, db, taskID, []entity.TaskEventKind{kind, opposite}, name)
	if err != nil {
		return err
	}
	if last != nil && last.Recent && last.Actor == actor && last.Kind == string(opposite) {
		// Undoing a change made a moment ago by the same hand: the pair says nothing.
		return deleteEvent(ctx, db, last.Id)
	}
	id, err := insertEvent(ctx, db, eventIn{TaskId: taskID, Kind: kind, Actor: actor, To: name})
	if err != nil {
		return err
	}
	if kind == entity.TaskEventAssigneeAdded {
		return notify(ctx, db, id, []string{name}, actor)
	}
	return nil
}

// notify gives every named live account except the actor an inbox row for the event.
func notify(ctx context.Context, db dependency.DB, eventID int, people []string, actor string) error {
	if len(people) == 0 {
		return nil
	}
	if err := storeutil.ExecNamed(ctx, db, `
		INSERT INTO task_inbox (event_id, recipient_id)
		SELECT :eventId, a.id FROM admins a
		WHERE a.username IN (:people) AND a.username <> :actor AND a.disabled = FALSE
		ON DUPLICATE KEY UPDATE task_inbox.id = task_inbox.id`,
		map[string]any{"eventId": eventID, "people": people, "actor": actor}); err != nil {
		return fmt.Errorf("failed to write task inbox: %w", err)
	}
	return nil
}

// followers are the people who follow a task without asking: its author, its assignees and everyone
// who commented on it.
func followers(ctx context.Context, db dependency.DB, taskID int) ([]string, error) {
	type row struct {
		Name string `db:"name"`
	}
	rows, err := storeutil.QueryListNamed[row](ctx, db, `
		SELECT created_by AS name FROM task WHERE id = :id AND created_by <> ''
		UNION SELECT username FROM task_assignee WHERE task_id = :id
		UNION SELECT author FROM task_comment WHERE task_id = :id AND author <> ''`,
		map[string]any{"id": taskID})
	if err != nil {
		return nil, fmt.Errorf("failed to read task followers: %w", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out, nil
}

// notifyFollowers writes an event line and tells the task's followers.
func notifyFollowers(ctx context.Context, db dependency.DB, e eventIn) error {
	id, err := insertEvent(ctx, db, e)
	if err != nil {
		return err
	}
	people, err := followers(ctx, db, e.TaskId)
	if err != nil {
		return err
	}
	return notify(ctx, db, id, people, e.Actor)
}

// taskLabel is "LEK-3 · title" (or the title alone when the task has no ticker) for a snapshot.
func taskLabel(ctx context.Context, db dependency.DB, id int) (string, error) {
	if id <= 0 {
		return "", nil
	}
	type row struct {
		Title  string         `db:"title"`
		Number sql.NullInt32  `db:"board_number"`
		Ticker sql.NullString `db:"ticker"`
	}
	r, err := storeutil.QueryNamedOne[row](ctx, db, `
		SELECT t.title, t.board_number, b.ticker FROM task t LEFT JOIN task_board b ON b.id = t.board_id
		WHERE t.id = :id`, map[string]any{"id": id})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read task label: %w", err)
	}
	if t := FormatTaskTicker(r.Ticker.String, r.Number); t != "" {
		return t + " · " + r.Title, nil
	}
	return r.Title, nil
}

func boardName(ctx context.Context, db dependency.DB, id int) (string, error) {
	n, err := storeutil.QueryNamedOne[struct {
		Name string `db:"name"`
	}](ctx, db, `SELECT name FROM task_board WHERE id = :id`, map[string]any{"id": id})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read board name: %w", err)
	}
	return n.Name, nil
}

// taskSnapshot is the part of a task row its field lines compare.
type taskSnapshot struct {
	Title     string         `db:"title"`
	Priority  sql.NullString `db:"priority"`
	DueDate   sql.NullTime   `db:"due_date"`
	StartDate sql.NullTime   `db:"start_date"`
	CreatedBy string         `db:"created_by"`
}

func readTaskSnapshot(ctx context.Context, db dependency.DB, id int) (taskSnapshot, []string, error) {
	snap, err := storeutil.QueryNamedOne[taskSnapshot](ctx, db,
		`SELECT title, priority, due_date, start_date, created_by FROM task WHERE id = :id FOR UPDATE`, map[string]any{"id": id})
	if err != nil {
		return taskSnapshot{}, nil, err
	}
	type row struct {
		Username string `db:"username"`
	}
	rows, err := storeutil.QueryListNamed[row](ctx, db,
		`SELECT username FROM task_assignee WHERE task_id = :id ORDER BY display_order, id`, map[string]any{"id": id})
	if err != nil {
		return taskSnapshot{}, nil, fmt.Errorf("failed to read task assignees: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Username)
	}
	return snap, names, nil
}

func dayText(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.UTC().Format("2006-01-02")
}

func priorityText(p string) string {
	if p == string(entity.TaskPriorityUnknown) {
		return ""
	}
	return p
}

// recordContentChanges compares the row before an UpdateTask with what it writes.
func recordContentChanges(ctx context.Context, db dependency.DB, id int, before taskSnapshot, beforeAssignees []string, t *entity.TaskInsert, actor string) error {
	fields := []eventIn{
		{Kind: entity.TaskEventTitle, From: before.Title, To: t.Title},
		{Kind: entity.TaskEventPriority, From: priorityText(before.Priority.String), To: priorityText(string(t.Priority))},
		{Kind: entity.TaskEventDue, From: dayText(before.DueDate), To: dayText(t.DueDate)},
		{Kind: entity.TaskEventStart, From: dayText(before.StartDate), To: dayText(t.StartDate)},
	}
	for _, f := range fields {
		f.TaskId, f.Actor = id, actor
		if err := recordFieldChange(ctx, db, f); err != nil {
			return err
		}
	}
	return recordAssigneeChanges(ctx, db, id, beforeAssignees, t.Assignees, actor)
}

// recordLinkChange writes the link line on both tasks, each from its own side.
func recordLinkChange(ctx context.Context, db dependency.DB, from, to int, kind entity.TaskLinkKind, actor string, added bool) error {
	k := entity.TaskEventLinkRemoved
	if added {
		k = entity.TaskEventLinkAdded
	}
	fromSide, toSide := string(kind), string(kind)
	if kind == entity.TaskLinkKindBlocks {
		toSide = "blocked_by"
	}
	fromLabel, err := taskLabel(ctx, db, from)
	if err != nil {
		return err
	}
	toLabel, err := taskLabel(ctx, db, to)
	if err != nil {
		return err
	}
	if _, err := insertEvent(ctx, db, eventIn{TaskId: from, Kind: k, Actor: actor, From: fromSide, To: toLabel, RefTaskId: to}); err != nil {
		return err
	}
	_, err = insertEvent(ctx, db, eventIn{TaskId: to, Kind: k, Actor: actor, From: toSide, To: fromLabel, RefTaskId: from})
	return err
}

// recordBlockerDone tells the followers of every open task the closed task blocked.
func recordBlockerDone(ctx context.Context, db dependency.DB, doneID int, actor string) error {
	type row struct {
		Id int `db:"id"`
	}
	blocked, err := storeutil.QueryListNamed[row](ctx, db, `
		SELECT t.id FROM task_link l JOIN task t ON t.id = l.to_task_id
		WHERE l.from_task_id = :id AND l.kind = 'blocks' AND t.archived_at IS NULL AND t.status <> 'done'`,
		map[string]any{"id": doneID})
	if err != nil {
		return fmt.Errorf("failed to read blocked tasks: %w", err)
	}
	if len(blocked) == 0 {
		return nil
	}
	label, err := taskLabel(ctx, db, doneID)
	if err != nil {
		return err
	}
	for _, b := range blocked {
		if err := notifyFollowers(ctx, db, eventIn{TaskId: b.Id, Kind: entity.TaskEventBlockerDone, Actor: actor, To: label, RefTaskId: doneID}); err != nil {
			return err
		}
	}
	return nil
}

// ListTaskEvents returns a task's history newest first. Comment lines are left out: the comments
// themselves are on the page.
func (s *Store) ListTaskEvents(ctx context.Context, taskID int) ([]entity.TaskEvent, error) {
	evs, err := storeutil.QueryListNamed[entity.TaskEvent](ctx, s.DB, `
		SELECT e.id, e.task_id, e.kind, e.actor, e.from_value, e.to_value, e.ref_task_id, e.comment_id,
		       e.created_at, e.updated_at, r.title AS ref_title, r.board_id AS ref_board_id, r.board_number AS ref_number
		FROM task_event e
		LEFT JOIN task r ON r.id = e.ref_task_id
		WHERE e.task_id = :taskId AND e.kind <> 'comment'
		ORDER BY e.id DESC
		LIMIT 500`, map[string]any{"taskId": taskID})
	if err != nil {
		return nil, fmt.Errorf("can't list task events: %w", err)
	}
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return nil, err
	}
	for i := range evs {
		if evs[i].RefBoardId.Valid {
			evs[i].RefTicker = FormatTaskTicker(tickers[int(evs[i].RefBoardId.Int32)], evs[i].RefNumber)
		}
	}
	return evs, nil
}

// inboxEventSQL is a person's event lines. A comment line is hidden when the same comment also
// mentions the person: the mention line says it already.
const inboxEventSQL = `
	FROM task_inbox i
	JOIN task_event e ON e.id = i.event_id
	JOIN task t ON t.id = e.task_id
	LEFT JOIN task r ON r.id = e.ref_task_id
	WHERE i.recipient_id = ` + meID + `
	  AND NOT (e.kind = 'comment' AND EXISTS (
	    SELECT 1 FROM task_mention m WHERE m.comment_id = e.comment_id AND m.mentioned_id = i.recipient_id))`

// ListTaskInbox returns a person's inbox newest first: event lines and mentions together (capped),
// and the count of all unread ones.
func (s *Store) ListTaskInbox(ctx context.Context, me string, limit int) ([]entity.TaskInboxItem, int, error) {
	if limit <= 0 {
		limit = defaultInbox
	}
	limit = min(limit, maxInbox)
	items, err := storeutil.QueryListNamed[entity.TaskInboxItem](ctx, s.DB, `
		SELECT * FROM (
		  (SELECT i.id, CASE e.kind WHEN 'assignee_added' THEN 'assigned' ELSE e.kind END AS kind,
		          e.task_id, t.title AS task_title, t.board_id, t.board_number, e.actor,
		          CASE WHEN e.kind = 'comment' THEN e.to_value ELSE '' END AS excerpt, e.comment_id,
		          e.ref_task_id, r.title AS ref_title, r.board_id AS ref_board_id, r.board_number AS ref_number,
		          i.created_at, i.read_at
		   `+inboxEventSQL+`
		   ORDER BY i.created_at DESC, i.id DESC LIMIT :limit)
		  UNION ALL
		  (SELECT m.id, 'mention' AS kind, m.task_id, t.title AS task_title, t.board_id, t.board_number, m.author AS actor,
		          m.excerpt, m.comment_id, NULL AS ref_task_id, NULL AS ref_title, NULL AS ref_board_id, NULL AS ref_number,
		          m.created_at, m.read_at
		   FROM task_mention m JOIN task t ON t.id = m.task_id
		   WHERE m.mentioned_id = `+meID+`
		   ORDER BY m.created_at DESC, m.id DESC LIMIT :limit)
		) x
		ORDER BY x.created_at DESC, x.id DESC
		LIMIT :limit`, map[string]any{"mentioned": me, "limit": limit})
	if err != nil {
		return nil, 0, fmt.Errorf("can't list task inbox: %w", err)
	}
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		items[i].TaskTicker = FormatTaskTicker(tickers[items[i].BoardId], items[i].Number)
		if items[i].RefBoardId.Valid {
			items[i].RefTicker = FormatTaskTicker(tickers[int(items[i].RefBoardId.Int32)], items[i].RefNumber)
		}
	}
	unread, err := s.unreadInbox(ctx, me)
	if err != nil {
		return nil, 0, err
	}
	return items, unread, nil
}

// ReadTaskInbox marks a person's inbox read: the given event lines and mentions, or everything.
// Returns what stays unread. Ids of other people's lines match nothing: the WHERE carries the person.
func (s *Store) ReadTaskInbox(ctx context.Context, me string, eventIDs, mentionIDs []int, all bool) (int, error) {
	err := s.txFunc(ctx, func(ctx context.Context, rep dependency.Repository) error {
		params := map[string]any{"mentioned": me}
		switch {
		case all:
			if err := storeutil.ExecNamed(ctx, rep.DB(),
				`UPDATE task_inbox SET read_at = CURRENT_TIMESTAMP WHERE recipient_id = `+meID+` AND read_at IS NULL`, params); err != nil {
				return fmt.Errorf("can't read all task inbox: %w", err)
			}
			if err := storeutil.ExecNamed(ctx, rep.DB(),
				`UPDATE task_mention SET read_at = CURRENT_TIMESTAMP WHERE mentioned_id = `+meID+` AND read_at IS NULL`, params); err != nil {
				return fmt.Errorf("can't read all task mentions: %w", err)
			}
		default:
			if len(eventIDs) > 0 {
				params["ids"] = eventIDs
				if err := storeutil.ExecNamed(ctx, rep.DB(),
					`UPDATE task_inbox SET read_at = CURRENT_TIMESTAMP
					 WHERE recipient_id = `+meID+` AND read_at IS NULL AND id IN (:ids)`, params); err != nil {
					return fmt.Errorf("can't read task inbox: %w", err)
				}
			}
			if len(mentionIDs) > 0 {
				params["mids"] = mentionIDs
				if err := storeutil.ExecNamed(ctx, rep.DB(),
					`UPDATE task_mention SET read_at = CURRENT_TIMESTAMP
					 WHERE mentioned_id = `+meID+` AND read_at IS NULL AND id IN (:mids)`, params); err != nil {
					return fmt.Errorf("can't read task mentions: %w", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return s.unreadInbox(ctx, me)
}

// ReadTaskInboxForTask marks read everything in a person's inbox about one task (opening the task).
func (s *Store) ReadTaskInboxForTask(ctx context.Context, me string, taskID int) (int, error) {
	params := map[string]any{"mentioned": me, "taskId": taskID}
	if err := storeutil.ExecNamed(ctx, s.DB, `
		UPDATE task_inbox i JOIN task_event e ON e.id = i.event_id
		SET i.read_at = CURRENT_TIMESTAMP
		WHERE i.recipient_id = `+meID+` AND i.read_at IS NULL AND e.task_id = :taskId`, params); err != nil {
		return 0, fmt.Errorf("can't read task inbox for task: %w", err)
	}
	if err := storeutil.ExecNamed(ctx, s.DB, `
		UPDATE task_mention SET read_at = CURRENT_TIMESTAMP
		WHERE mentioned_id = `+meID+` AND read_at IS NULL AND task_id = :taskId`, params); err != nil {
		return 0, fmt.Errorf("can't read task mentions for task: %w", err)
	}
	return s.unreadInbox(ctx, me)
}

func (s *Store) unreadInbox(ctx context.Context, me string) (int, error) {
	params := map[string]any{"mentioned": me}
	events, err := storeutil.QueryCountNamed(ctx, s.DB, `SELECT COUNT(*) `+inboxEventSQL+` AND i.read_at IS NULL`, params)
	if err != nil {
		return 0, fmt.Errorf("can't count unread task inbox: %w", err)
	}
	mentions, err := s.unreadMentions(ctx, me)
	if err != nil {
		return 0, err
	}
	return events + mentions, nil
}

// ListTaskReminderPeople returns the live accounts that have an open task due by `until` or an unread
// inbox line, the only people a reminder letter can have something to say to.
func (s *Store) ListTaskReminderPeople(ctx context.Context, until time.Time) ([]entity.TaskReminderPerson, error) {
	people, err := storeutil.QueryListNamed[entity.TaskReminderPerson](ctx, s.DB, `
		SELECT a.id, a.username FROM admins a
		WHERE a.disabled = FALSE AND (
		  EXISTS (SELECT 1 FROM task_assignee ta JOIN task t ON t.id = ta.task_id
		          WHERE ta.username = a.username AND t.archived_at IS NULL AND t.status <> 'done'
		            AND t.due_date IS NOT NULL AND t.due_date < :until)
		  OR EXISTS (SELECT 1 FROM task_inbox i WHERE i.recipient_id = a.id AND i.read_at IS NULL)
		  OR EXISTS (SELECT 1 FROM task_mention m WHERE m.mentioned_id = a.id AND m.read_at IS NULL))
		ORDER BY a.id`, map[string]any{"until": until.UTC()})
	if err != nil {
		return nil, fmt.Errorf("can't list task reminder people: %w", err)
	}
	return people, nil
}

// ListTasksDueBefore returns a person's open tasks due before `until`, soonest first.
func (s *Store) ListTasksDueBefore(ctx context.Context, username string, until time.Time) ([]entity.TaskDigestTask, error) {
	tasks, err := storeutil.QueryListNamed[entity.TaskDigestTask](ctx, s.DB, `
		SELECT t.id, t.title, t.board_id, t.board_number, t.due_date, t.status, '' AS assignees
		FROM task t JOIN task_assignee ta ON ta.task_id = t.id
		WHERE ta.username = :username AND t.archived_at IS NULL AND t.status <> 'done'
		  AND t.due_date IS NOT NULL AND t.due_date < :until
		ORDER BY t.due_date, t.id
		LIMIT 50`, map[string]any{"username": username, "until": until.UTC()})
	if err != nil {
		return nil, fmt.Errorf("can't list tasks due: %w", err)
	}
	tickers, err := s.boardTickerMap(ctx)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		tasks[i].Ticker = FormatTaskTicker(tickers[tasks[i].BoardId], tasks[i].Number)
	}
	return tasks, nil
}

// MarkTaskNoticeSent records a reminder letter; false when it was already recorded (another replica
// or an earlier tick sent it).
func (s *Store) MarkTaskNoticeSent(ctx context.Context, recipientID int, kind, key string) (bool, error) {
	n, err := storeutil.ExecNamedRows(ctx, s.DB, `
		INSERT INTO task_notice_sent (recipient_id, kind, notice_key) VALUES (:rid, :kind, :key)
		ON DUPLICATE KEY UPDATE task_notice_sent.id = task_notice_sent.id`,
		map[string]any{"rid": recipientID, "kind": kind, "key": key})
	if err != nil {
		return false, fmt.Errorf("can't mark task notice sent: %w", err)
	}
	return n == 1, nil
}

// UnmarkTaskNoticeSent forgets a notice whose letter could not be queued, so the next tick retries it.
func (s *Store) UnmarkTaskNoticeSent(ctx context.Context, recipientID int, kind, key string) error {
	if err := storeutil.ExecNamed(ctx, s.DB,
		`DELETE FROM task_notice_sent WHERE recipient_id = :rid AND kind = :kind AND notice_key = :key`,
		map[string]any{"rid": recipientID, "kind": kind, "key": key}); err != nil {
		return fmt.Errorf("can't unmark task notice: %w", err)
	}
	return nil
}
