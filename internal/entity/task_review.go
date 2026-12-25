package entity

import (
	"errors"
	"time"
)

var ErrReviewConflict = errors.New("review no longer matches the task, assignee or deployed version")
var ErrReviewDenied = errors.New("only the assigned developer or the selected reviewer can perform this action")

// TaskReview is an attempt, not a second copy of the task. IDs remain stable across renames.
type TaskReview struct {
	TaskID    int       `db:"task_id"`
	Attempt   int       `db:"attempt"`
	Ticker    string    `db:"ticker"`
	Reviewer  string    `db:"reviewer"`
	Developer string    `db:"developer"`
	Result    string    `db:"result"`
	Report    string    `db:"report"`
	Revision  string    `db:"revision"`
	Feedback  string    `db:"feedback"`
	UpdatedAt time.Time `db:"updated_at"`
}
