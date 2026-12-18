package entity

import (
	"database/sql"
	"time"
)

// TaskEventKind is what one task_event line says happened (0513).
type TaskEventKind string

const (
	TaskEventCreated         TaskEventKind = "created"
	TaskEventStatus          TaskEventKind = "status"
	TaskEventBoard           TaskEventKind = "board"
	TaskEventTitle           TaskEventKind = "title"
	TaskEventPriority        TaskEventKind = "priority"
	TaskEventDue             TaskEventKind = "due"
	TaskEventStart           TaskEventKind = "start"
	TaskEventAssigneeAdded   TaskEventKind = "assignee_added"
	TaskEventAssigneeRemoved TaskEventKind = "assignee_removed"
	TaskEventParent          TaskEventKind = "parent"
	TaskEventLinkAdded       TaskEventKind = "link_added"
	TaskEventLinkRemoved     TaskEventKind = "link_removed"
	TaskEventComment         TaskEventKind = "comment"
	TaskEventBlockerDone     TaskEventKind = "blocker_done"
)

// TaskEvent is one line of a task's change history. From/To are text snapshots; for a link line To is
// the link as seen from this task (blocks, blocked_by, relates); for a comment line To is its excerpt.
// RefTicker / RefTitle are the other task's current ticker and title ("" when it is gone).
type TaskEvent struct {
	Id         int            `db:"id"`
	TaskId     int            `db:"task_id"`
	Kind       TaskEventKind  `db:"kind"`
	Actor      string         `db:"actor"`
	FromValue  string         `db:"from_value"`
	ToValue    string         `db:"to_value"`
	RefTaskId  sql.NullInt32  `db:"ref_task_id"`
	RefTitle   sql.NullString `db:"ref_title"`
	RefBoardId sql.NullInt32  `db:"ref_board_id"`
	RefNumber  sql.NullInt32  `db:"ref_number"`
	RefTicker  string         `db:"-"`
	CommentId  sql.NullInt32  `db:"comment_id"`
	CreatedAt  time.Time      `db:"created_at"`
	UpdatedAt  time.Time      `db:"updated_at"`
}

// TaskInboxKind is the kind of one inbox line.
type TaskInboxKind string

const (
	TaskInboxMention     TaskInboxKind = "mention"
	TaskInboxAssigned    TaskInboxKind = "assigned"
	TaskInboxComment     TaskInboxKind = "comment"
	TaskInboxBlockerDone TaskInboxKind = "blocker_done"
)

// TaskInboxItem is one line of a person's inbox: a task_inbox row (an event) or a task_mention.
// Id is the row id in its own table: Kind mention → task_mention.id, otherwise task_inbox.id.
type TaskInboxItem struct {
	Id         int            `db:"id"`
	Kind       TaskInboxKind  `db:"kind"`
	TaskId     int            `db:"task_id"`
	TaskTitle  string         `db:"task_title"`
	BoardId    int            `db:"board_id"`
	Number     sql.NullInt32  `db:"board_number"`
	TaskTicker string         `db:"-"`
	Actor      string         `db:"actor"`
	Excerpt    string         `db:"excerpt"`
	CommentId  sql.NullInt32  `db:"comment_id"`
	RefTaskId  sql.NullInt32  `db:"ref_task_id"`
	RefTitle   sql.NullString `db:"ref_title"`
	RefBoardId sql.NullInt32  `db:"ref_board_id"`
	RefNumber  sql.NullInt32  `db:"ref_number"`
	RefTicker  string         `db:"-"`
	CreatedAt  time.Time      `db:"created_at"`
	ReadAt     sql.NullTime   `db:"read_at"`
}

// TaskDigestTask is one task of a reminder letter.
type TaskDigestTask struct {
	Id        int           `db:"id"`
	Title     string        `db:"title"`
	BoardId   int           `db:"board_id"`
	Number    sql.NullInt32 `db:"board_number"`
	Ticker    string        `db:"-"`
	DueDate   time.Time     `db:"due_date"`
	Status    TaskStatus    `db:"status"`
	Assignees string        `db:"assignees"` // comma-joined usernames, for the per-person split
}

// TaskReminderPerson is an account the reminder worker may write to.
type TaskReminderPerson struct {
	Id       int    `db:"id"`
	Username string `db:"username"`
}
