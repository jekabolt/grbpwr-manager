package entity

import (
	"database/sql"
	"time"
)

// TaskMentionInsert is one "@username" to record (0505). CommentId 0 = the task description.
type TaskMentionInsert struct {
	TaskId    int
	CommentId int
	// MentionedId is the account resolved when the text was parsed; Mentioned is its username.
	MentionedId int
	Mentioned   string
	Author      string
	Excerpt     string
}

// TaskMention is a stored mention with the title of its task, as the mentioned person's list shows it.
type TaskMention struct {
	Id        int           `db:"id"`
	TaskId    int           `db:"task_id"`
	TaskTitle string        `db:"task_title"`
	CommentId sql.NullInt32 `db:"comment_id"`
	Mentioned string        `db:"mentioned"`
	Author    string        `db:"author"`
	Excerpt   string        `db:"excerpt"`
	CreatedAt time.Time     `db:"created_at"`
	ReadAt    sql.NullTime  `db:"read_at"`
}
