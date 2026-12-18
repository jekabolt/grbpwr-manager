package entity

import (
	"errors"
	"time"
)

var (
	// ErrTaskTemplateEmpty: the tree to save has no task (the root is archived or missing).
	ErrTaskTemplateEmpty = errors.New("task template has no tasks")
	// ErrTaskTemplateTooBig: the tree is over TaskTemplateMaxNodes tasks or TaskTemplateMaxDepth levels.
	ErrTaskTemplateTooBig = errors.New("task template tree is too big")
)

const (
	// TaskTemplateMaxNodes caps one template's tree; a garment chain is tens of tasks.
	TaskTemplateMaxNodes = 200
	// TaskTemplateMaxDepth caps nesting (root = 1).
	TaskTemplateMaxDepth = 6
	// TaskTemplateNameMax is the name column width.
	TaskTemplateNameMax = 64
)

// TaskTemplateNode is one task of a saved template tree, stored as JSON in task_template.tree.
// Dates are offsets in seconds from day 0 (UTC midnight of the day the source root was created),
// so a copy lands on a new day 0 with every gap kept.
type TaskTemplateNode struct {
	Title          string              `json:"title"`
	Description    string              `json:"description,omitempty"`
	Priority       TaskPriority        `json:"priority,omitempty"`
	Labels         []string            `json:"labels,omitempty"`
	Assignees      []string            `json:"assignees,omitempty"`
	DueOffsetSec   *int64              `json:"due_offset_sec,omitempty"`
	StartOffsetSec *int64              `json:"start_offset_sec,omitempty"`
	Checklist      []string            `json:"checklist,omitempty"`
	Children       []*TaskTemplateNode `json:"children,omitempty"`
}

// Walk visits the node and its subtree depth-first, depth starting at 1.
func (n *TaskTemplateNode) Walk(f func(node *TaskTemplateNode, depth int)) {
	var walk func(*TaskTemplateNode, int)
	walk = func(x *TaskTemplateNode, d int) {
		f(x, d)
		for _, c := range x.Children {
			walk(c, d+1)
		}
	}
	walk(n, 1)
}

// TaskTemplateSummary is a template as the list shows it.
type TaskTemplateSummary struct {
	Id             int
	Name           string
	Title          string
	TaskCount      int
	ChecklistCount int
	Assignees      []string
	SpanDays       int
	CreatedBy      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// SummarizeTaskTemplate fills the counts of a summary from its tree.
func SummarizeTaskTemplate(root *TaskTemplateNode) (title string, tasks, checklist int, assignees []string, spanDays int) {
	seen := map[string]struct{}{}
	var maxOff int64
	root.Walk(func(n *TaskTemplateNode, _ int) {
		tasks++
		checklist += len(n.Checklist)
		for _, a := range n.Assignees {
			if _, ok := seen[a]; !ok {
				seen[a] = struct{}{}
				assignees = append(assignees, a)
			}
		}
		for _, off := range []*int64{n.DueOffsetSec, n.StartOffsetSec} {
			if off != nil && *off > maxOff {
				maxOff = *off
			}
		}
	})
	return root.Title, tasks, checklist, assignees, int(maxOff / 86400)
}

// TaskTemplateCopy is a request to materialize a template.
type TaskTemplateCopy struct {
	TemplateId int
	Board      TaskBoardRef
	Status     TaskStatus
	StartDay   time.Time // day 0 of the copy; truncated to UTC midnight
	Title      string    // optional root title
	CreatedBy  string
}

// TaskDay0 is the UTC midnight of t's day.
func TaskDay0(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
