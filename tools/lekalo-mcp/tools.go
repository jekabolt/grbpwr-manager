package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type obj = map[string]any

// ---- small helpers over the gateway's camelCase JSON ----

func str(m obj, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

func num(m obj, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

func sub(m obj, k string) obj {
	if v, ok := m[k].(map[string]any); ok {
		return v
	}
	return obj{}
}

func list(m obj, k string) []obj {
	raw, _ := m[k].([]any)
	out := make([]obj, 0, len(raw))
	for _, r := range raw {
		if o, ok := r.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

func strs(m obj, k string) []string {
	raw, _ := m[k].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if s, ok := r.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func day(ts string) string {
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.Format("2006-01-02")
	}
	return ts
}

func minute(ts string) string {
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.Local().Format("2006-01-02 15:04")
	}
	return ts
}

// ---- statuses, priorities ----

var statuses = []string{"backlog", "todo", "in_progress", "review", "done"}

func statusEnum(s string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(s))
	k = strings.NewReplacer(" ", "_", "-", "_").Replace(k)
	switch k {
	case "":
		return "", nil
	case "in progress", "inprogress", "doing", "progress":
		k = "in_progress"
	case "to_do":
		k = "todo"
	}
	for _, v := range statuses {
		if v == k {
			return "TASK_STATUS_" + strings.ToUpper(k), nil
		}
	}
	return "", fmt.Errorf("unknown column %q: use one of %s", s, strings.Join(statuses, ", "))
}

func statusName(e string) string {
	return strings.ToLower(strings.TrimPrefix(e, "TASK_STATUS_"))
}

func priorityEnum(s string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(s))
	switch k {
	case "", "none", "unset":
		return "TASK_PRIORITY_UNKNOWN", nil
	case "low", "medium", "high", "urgent":
		return "TASK_PRIORITY_" + strings.ToUpper(k), nil
	}
	return "", fmt.Errorf("unknown priority %q: low, medium, high, urgent or none", s)
}

func priorityName(e string) string {
	if e == "" || e == "TASK_PRIORITY_UNKNOWN" {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(e, "TASK_PRIORITY_"))
}

// dateTS turns YYYY-MM-DD (or RFC3339) into the RFC3339 the gateway wants; "" = clear (nil).
func dateTS(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "none") {
		return nil, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Add(12 * time.Hour).UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return nil, fmt.Errorf("date %q: use YYYY-MM-DD", s)
}

// ---- boards and task references ----

type board struct {
	ID     int
	Name   string
	Ticker string
}

func (c *client) boards(ctx context.Context) ([]board, []obj, error) {
	var r obj
	if err := c.call(ctx, http.MethodGet, "/api/admin/task/board/list", nil, &r); err != nil {
		return nil, nil, err
	}
	raw := list(r, "boards")
	out := make([]board, 0, len(raw))
	for _, b := range raw {
		out = append(out, board{ID: num(b, "id"), Name: str(b, "name"), Ticker: str(b, "ticker")})
	}
	return out, raw, nil
}

// resolveBoard accepts a board id or name (exact, case-insensitive; else a unique substring).
func (c *client) resolveBoard(ctx context.Context, ref string) (board, error) {
	bs, _, err := c.boards(ctx)
	if err != nil {
		return board{}, err
	}
	ref = strings.TrimSpace(ref)
	if id, err := strconv.Atoi(ref); err == nil {
		for _, b := range bs {
			if b.ID == id {
				return b, nil
			}
		}
	}
	var hits []board
	for _, b := range bs {
		if strings.EqualFold(b.Name, ref) || (b.Ticker != "" && strings.EqualFold(b.Ticker, ref)) {
			return b, nil
		}
		if strings.Contains(strings.ToLower(b.Name), strings.ToLower(ref)) {
			hits = append(hits, b)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	names := make([]string, 0, len(bs))
	for _, b := range bs {
		names = append(names, fmt.Sprintf("%q (%d)", b.Name, b.ID))
	}
	return board{}, fmt.Errorf("board %q not found; boards: %s", ref, strings.Join(names, ", "))
}

func (c *client) boardName(ctx context.Context, id int) string {
	bs, _, err := c.boards(ctx)
	if err == nil {
		for _, b := range bs {
			if b.ID == id {
				return b.Name
			}
		}
	}
	return strconv.Itoa(id)
}

var tickerRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-\d+$`)

// resolveTask accepts a task id ("96", "#96") or a board ticker ("LEK-67"). A ticker is looked up
// through the list search and matched against every text field of the found tasks, so it works
// whatever the ticker field is called.
func (c *client) resolveTask(ctx context.Context, ref string) (int, error) {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "#")
	if id, err := strconv.Atoi(ref); err == nil && id > 0 {
		return id, nil
	}
	if !tickerRe.MatchString(ref) {
		return 0, fmt.Errorf("task %q: give a task number or a ticker like LEK-67", ref)
	}
	v := url.Values{"query": {ref}, "includeArchived": {"true"}, "limit": {"50"}}
	var r obj
	if err := c.call(ctx, http.MethodGet, "/api/admin/task/list"+q(v), nil, &r); err != nil {
		return 0, err
	}
	for _, t := range list(r, "tasks") {
		if hasString(t, ref) {
			return num(t, "id"), nil
		}
	}
	return 0, fmt.Errorf("no task with ticker %s", strings.ToUpper(ref))
}

func hasString(v any, want string) bool {
	switch x := v.(type) {
	case string:
		return strings.EqualFold(x, want)
	case map[string]any:
		for k, e := range x {
			if k == "description" || k == "title" {
				continue
			}
			if hasString(e, want) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if hasString(e, want) {
				return true
			}
		}
	}
	return false
}

// ticker returns the task's ticker (board key + number within the board, e.g. LEK-67).
func ticker(t obj) string {
	for _, k := range []string{"ticker", "key", "code"} {
		if s := str(t, k); s != "" {
			return s
		}
	}
	return ""
}

func taskLabel(t obj) string {
	if tk := ticker(t); tk != "" {
		return fmt.Sprintf("%s (#%d)", tk, num(t, "id"))
	}
	return fmt.Sprintf("#%d", num(t, "id"))
}

func assignees(in obj) string {
	as := strs(in, "assignees")
	if len(as) == 0 && str(in, "assignee") != "" {
		as = []string{str(in, "assignee")}
	}
	return strings.Join(as, ", ")
}

func taskLine(t obj) string {
	in := sub(t, "task")
	var extra []string
	if a := assignees(in); a != "" {
		extra = append(extra, "@"+a)
	}
	if p := priorityName(str(in, "priority")); p != "" {
		extra = append(extra, p)
	}
	if d := str(in, "dueDate"); d != "" {
		extra = append(extra, "due "+day(d))
	}
	if ls := strs(in, "labels"); len(ls) > 0 {
		extra = append(extra, "["+strings.Join(ls, ", ")+"]")
	}
	if str(t, "archivedAt") != "" {
		extra = append(extra, "archived")
	}
	line := fmt.Sprintf("%s [%s] %s", taskLabel(t), statusName(str(t, "status")), str(in, "title"))
	if len(extra) > 0 {
		line += " — " + strings.Join(extra, " · ")
	}
	return line
}

func (c *client) getTask(ctx context.Context, id int) (obj, error) {
	var r obj
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/api/admin/task/%d", id), nil, &r); err != nil {
		return nil, err
	}
	return r, nil
}

func fileLine(f obj) string {
	link := str(f, "url")
	if link == "" {
		link = str(f, "downloadUrl")
	}
	return fmt.Sprintf("file %d: %s (%s, %d KB) %s", num(f, "id"), str(f, "fileName"), str(f, "contentType"),
		(num(f, "sizeBytes")+1023)/1024, link)
}

// ---- tool inputs ----

type noArgs struct{}

type listTasksIn struct {
	Board           string `json:"board,omitempty" jsonschema:"board name, key (e.g. LEK) or id (see list_boards); empty = all boards"`
	Column          string `json:"column,omitempty" jsonschema:"backlog, todo, in_progress, review or done; empty = all columns"`
	Query           string `json:"query,omitempty" jsonschema:"text search over title, description, comments, checklist; also a task number or ticker"`
	Assignee        string `json:"assignee,omitempty" jsonschema:"username of the assignee"`
	IncludeArchived bool   `json:"include_archived,omitempty" jsonschema:"also list archived tasks"`
	Limit           int    `json:"limit,omitempty" jsonschema:"max tasks to return (default 100)"`
}

type taskRef struct {
	Task string `json:"task" jsonschema:"task number (e.g. 96) or ticker (e.g. LEK-67)"`
}

type createTaskIn struct {
	Board       string   `json:"board" jsonschema:"board name, key or id"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty" jsonschema:"markdown"`
	Column      string   `json:"column,omitempty" jsonschema:"backlog, todo (default), in_progress, review or done"`
	Assignees   []string `json:"assignees,omitempty" jsonschema:"usernames"`
	Priority    string   `json:"priority,omitempty" jsonschema:"low, medium, high or urgent"`
	DueDate     string   `json:"due_date,omitempty" jsonschema:"YYYY-MM-DD"`
	Labels      []string `json:"labels,omitempty"`
	ParentTask  string   `json:"parent_task,omitempty" jsonschema:"make it a subtask of this task (number or ticker)"`
}

type updateTaskIn struct {
	Task        string    `json:"task" jsonschema:"task number or ticker"`
	Title       *string   `json:"title,omitempty"`
	Description *string   `json:"description,omitempty" jsonschema:"markdown; replaces the whole description"`
	Assignees   *[]string `json:"assignees,omitempty" jsonschema:"usernames; replaces the list; [] = nobody"`
	Priority    *string   `json:"priority,omitempty" jsonschema:"low, medium, high, urgent or none"`
	DueDate     *string   `json:"due_date,omitempty" jsonschema:"YYYY-MM-DD; empty string clears"`
	StartDate   *string   `json:"start_date,omitempty" jsonschema:"planned start YYYY-MM-DD; empty string clears"`
	Labels      *[]string `json:"labels,omitempty" jsonschema:"replaces the label list"`
}

type moveTaskIn struct {
	Task     string `json:"task" jsonschema:"task number or ticker"`
	Column   string `json:"column,omitempty" jsonschema:"target column: backlog, todo, in_progress, review or done; empty = keep"`
	Board    string `json:"board,omitempty" jsonschema:"target board name, key or id; empty = keep"`
	Position *int   `json:"position,omitempty" jsonschema:"0-based place in the target column; omitted = end of the column"`
}

type commentIn struct {
	Task string `json:"task" jsonschema:"task number or ticker"`
	Body string `json:"body" jsonschema:"comment text (markdown)"`
}

type uploadIn struct {
	Path     string `json:"path" jsonschema:"absolute path of a local file"`
	Task     string `json:"task,omitempty" jsonschema:"attach to this task (number or ticker); empty = only upload"`
	FileName string `json:"file_name,omitempty" jsonschema:"name to store it under; default = the file's own name"`
}

type fileTaskIn struct {
	Task   string `json:"task" jsonschema:"task number or ticker"`
	FileID int    `json:"file_id" jsonschema:"file id (from get_task or upload_file)"`
}

type fileIn struct {
	FileID int `json:"file_id" jsonschema:"file id"`
}

// ---- registration ----

func register(s *mcp.Server, c *client) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(s, &mcp.Tool{Name: "list_boards", Description: "List the team's task boards with their active task counts.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, any, error) {
			_, raw, err := c.boards(ctx)
			if err != nil {
				return nil, nil, err
			}
			var b strings.Builder
			fmt.Fprintf(&b, "team %s — %d boards\n", c.team, len(raw))
			for _, x := range raw {
				name := str(x, "name")
				if tk := str(x, "ticker"); tk != "" {
					name += " (" + tk + ")"
				}
				fmt.Fprintf(&b, "board %d: %s — %d active, %d archived\n", num(x, "id"), name,
					num(x, "taskCount"), num(x, "archivedTaskCount"))
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "list_tasks", Description: "List or search tasks, optionally by board, column and assignee. Lines read: number/ticker [column] title — assignees · priority · due · [labels].", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in listTasksIn) (*mcp.CallToolResult, any, error) {
			v := url.Values{}
			if in.Board != "" {
				b, err := c.resolveBoard(ctx, in.Board)
				if err != nil {
					return nil, nil, err
				}
				v.Set("boardId", strconv.Itoa(b.ID))
			}
			st, err := statusEnum(in.Column)
			if err != nil {
				return nil, nil, err
			}
			if st != "" {
				v.Set("status", st)
			}
			if in.Query != "" {
				v.Set("query", in.Query)
			}
			if in.Assignee != "" {
				v.Set("assignee", in.Assignee)
			}
			if in.IncludeArchived {
				v.Set("includeArchived", "true")
			}
			lim := in.Limit
			if lim <= 0 {
				lim = 100
			}
			v.Set("limit", strconv.Itoa(lim))
			var r obj
			if err := c.call(ctx, http.MethodGet, "/api/admin/task/list"+q(v), nil, &r); err != nil {
				return nil, nil, err
			}
			ts := list(r, "tasks")
			var b strings.Builder
			fmt.Fprintf(&b, "%d of %d tasks\n", len(ts), num(r, "total"))
			names := map[int]string{}
			if bs, _, err := c.boards(ctx); err == nil {
				for _, x := range bs {
					names[x.ID] = x.Name
				}
			}
			for _, t := range ts {
				line := taskLine(t)
				if in.Board == "" {
					line += " · board " + names[num(t, "boardId")]
				}
				b.WriteString(line + "\n")
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "get_task", Description: "Read one task in full: description, checklist, subtasks, attached files with links, comments and column history.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in taskRef) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			r, err := c.getTask(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			var cm obj
			if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/api/admin/task/%d/comments", id), nil, &cm); err != nil {
				return nil, nil, err
			}
			t := sub(r, "task")
			in2 := sub(t, "task")
			var b strings.Builder
			fmt.Fprintf(&b, "%s %s\n", taskLabel(t), str(in2, "title"))
			fmt.Fprintf(&b, "board: %s · column: %s · position: %d\n", c.boardName(ctx, num(t, "boardId")), statusName(str(t, "status")), num(t, "position"))
			fmt.Fprintf(&b, "created by %s %s · updated %s\n", str(t, "createdBy"), minute(str(t, "createdAt")), minute(str(t, "updatedAt")))
			if a := assignees(in2); a != "" {
				fmt.Fprintf(&b, "assignees: %s\n", a)
			}
			if p := priorityName(str(in2, "priority")); p != "" {
				fmt.Fprintf(&b, "priority: %s\n", p)
			}
			if d := str(in2, "startDate"); d != "" {
				fmt.Fprintf(&b, "planned start: %s\n", day(d))
			}
			if d := str(in2, "dueDate"); d != "" {
				fmt.Fprintf(&b, "due: %s\n", day(d))
			}
			if ls := strs(in2, "labels"); len(ls) > 0 {
				fmt.Fprintf(&b, "labels: %s\n", strings.Join(ls, ", "))
			}
			if p := num(t, "parentTaskId"); p > 0 {
				fmt.Fprintf(&b, "subtask of #%d\n", p)
			}
			if n := num(t, "subtaskTotal"); n > 0 {
				fmt.Fprintf(&b, "subtasks: %d/%d done\n", num(t, "subtaskDone"), n)
			}
			if str(t, "archivedAt") != "" {
				fmt.Fprintf(&b, "ARCHIVED %s\n", minute(str(t, "archivedAt")))
			}
			if d := strings.TrimSpace(str(in2, "description")); d != "" {
				fmt.Fprintf(&b, "\n## description\n%s\n", d)
			}
			if cl := list(t, "checklist"); len(cl) > 0 {
				b.WriteString("\n## checklist\n")
				for _, it := range cl {
					mark := " "
					if it["isDone"] == true {
						mark = "x"
					}
					fmt.Fprintf(&b, "- [%s] %s\n", mark, str(it, "content"))
				}
			}
			files, media := list(r, "files"), list(t, "media")
			if len(files)+len(media) > 0 {
				b.WriteString("\n## attachments (links expire; get_file_link renews)\n")
				for _, f := range files {
					b.WriteString(fileLine(f) + "\n")
				}
				for _, m := range media {
					full := sub(sub(m, "media"), "fullSize")
					fmt.Fprintf(&b, "media %d: %s\n", num(m, "id"), str(full, "mediaUrl"))
				}
			}
			if ls := list(t, "links"); len(ls) > 0 {
				b.WriteString("\n## linked tasks\n")
				for _, l := range ls {
					fmt.Fprintf(&b, "- %s #%d %s [%s]\n", strings.ToLower(strings.TrimPrefix(str(l, "kind"), "TASK_LINK_KIND_")),
						num(l, "taskId"), str(l, "title"), statusName(str(l, "status")))
				}
			}
			if cs := list(cm, "comments"); len(cs) > 0 {
				b.WriteString("\n## comments\n")
				for _, x := range cs {
					fmt.Fprintf(&b, "- %s, %s: %s\n", str(x, "author"), minute(str(x, "createdAt")), str(x, "body"))
				}
			}
			if hs := list(r, "statusHistory"); len(hs) > 0 {
				b.WriteString("\n## column history\n")
				for _, h := range hs {
					from := statusName(str(h, "fromStatus"))
					if from == "unknown" {
						from = "created"
					}
					fmt.Fprintf(&b, "- %s %s → %s by %s\n", minute(str(h, "changedAt")), from,
						statusName(str(h, "toStatus")), str(h, "changedBy"))
				}
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "create_task", Description: "Create a task on a board (default column: todo). Returns its number."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in createTaskIn) (*mcp.CallToolResult, any, error) {
			if strings.TrimSpace(in.Title) == "" {
				return nil, nil, errors.New("title is required")
			}
			b, err := c.resolveBoard(ctx, in.Board)
			if err != nil {
				return nil, nil, err
			}
			st, err := statusEnum(in.Column)
			if err != nil {
				return nil, nil, err
			}
			if st == "" {
				st = "TASK_STATUS_TODO"
			}
			pr, err := priorityEnum(in.Priority)
			if err != nil {
				return nil, nil, err
			}
			due, err := dateTS(in.DueDate)
			if err != nil {
				return nil, nil, err
			}
			task := obj{"title": in.Title, "description": in.Description, "priority": pr, "labels": nonNil(in.Labels)}
			if len(in.Assignees) > 0 {
				task["assignees"] = in.Assignees
				task["assignee"] = in.Assignees[0]
			}
			if due != nil {
				task["dueDate"] = due
			}
			req := obj{"task": task, "status": st, "boardId": b.ID}
			if in.ParentTask != "" {
				pid, err := c.resolveTask(ctx, in.ParentTask)
				if err != nil {
					return nil, nil, err
				}
				req["parentTaskId"] = pid
			}
			var r obj
			if err := c.call(ctx, http.MethodPost, "/api/admin/task/add", req, &r); err != nil {
				return nil, nil, err
			}
			id := num(r, "id")
			label := fmt.Sprintf("#%d", id)
			if g, err := c.getTask(ctx, id); err == nil {
				label = taskLabel(sub(g, "task"))
			}
			return text(fmt.Sprintf("created %s on %s in %s: %s", label, b.Name, statusName(st), in.Title)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "update_task", Description: "Edit a task's content. Only the fields given change; everything else (attachments, links, other fields) is kept. Column and board change through move_task."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in updateTaskIn) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			r, err := c.getTask(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			t := sub(r, "task")
			content := sub(t, "task") // full round-trip: UpdateTask replaces the whole content
			if len(content) == 0 {
				return nil, nil, errors.New("task content missing in the answer")
			}
			var changed []string
			if in.Title != nil {
				if strings.TrimSpace(*in.Title) == "" {
					return nil, nil, errors.New("title cannot be empty")
				}
				content["title"], changed = *in.Title, append(changed, "title")
			}
			if in.Description != nil {
				content["description"], changed = *in.Description, append(changed, "description")
			}
			if in.Assignees != nil {
				content["assignees"] = nonNil(*in.Assignees)
				content["assignee"] = ""
				if len(*in.Assignees) > 0 {
					content["assignee"] = (*in.Assignees)[0]
				}
				changed = append(changed, "assignees")
			}
			if in.Priority != nil {
				p, err := priorityEnum(*in.Priority)
				if err != nil {
					return nil, nil, err
				}
				content["priority"], changed = p, append(changed, "priority")
			}
			if in.DueDate != nil {
				d, err := dateTS(*in.DueDate)
				if err != nil {
					return nil, nil, err
				}
				content["dueDate"], changed = d, append(changed, "due date")
			}
			if in.StartDate != nil {
				d, err := dateTS(*in.StartDate)
				if err != nil {
					return nil, nil, err
				}
				content["startDate"], changed = d, append(changed, "start date")
			}
			if in.Labels != nil {
				content["labels"], changed = nonNil(*in.Labels), append(changed, "labels")
			}
			if len(changed) == 0 {
				return nil, nil, errors.New("nothing to change")
			}
			if err := c.call(ctx, http.MethodPost, "/api/admin/task/update", obj{"id": id, "task": content}, nil); err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("updated %s: %s", taskLabel(t), strings.Join(changed, ", "))), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "move_task", Description: "Move a task to another column and/or board, or to a place within its column."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in moveTaskIn) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			r, err := c.getTask(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			t := sub(r, "task")
			st, err := statusEnum(in.Column)
			if err != nil {
				return nil, nil, err
			}
			if st == "" {
				st = str(t, "status")
			}
			bid := num(t, "boardId")
			if in.Board != "" {
				b, err := c.resolveBoard(ctx, in.Board)
				if err != nil {
					return nil, nil, err
				}
				bid = b.ID
			}
			pos := 0
			if in.Position != nil {
				pos = *in.Position
			} else {
				// End of the target column: the count of its active cards (itself excluded).
				v := url.Values{"boardId": {strconv.Itoa(bid)}, "status": {st}, "limit": {"1"}}
				var lr obj
				if err := c.call(ctx, http.MethodGet, "/api/admin/task/list"+q(v), nil, &lr); err != nil {
					return nil, nil, err
				}
				pos = num(lr, "total")
				if bid == num(t, "boardId") && st == str(t, "status") && pos > 0 {
					pos--
				}
			}
			req := obj{"id": id, "status": st, "position": pos, "boardId": bid}
			if err := c.call(ctx, http.MethodPost, "/api/admin/task/move", req, nil); err != nil {
				return nil, nil, err
			}
			label := taskLabel(t)
			// A move to another board gives the task that board's next number, so a new ticker.
			if bid != num(t, "boardId") {
				if g, err := c.getTask(ctx, id); err == nil {
					label += " → " + taskLabel(sub(g, "task"))
				}
			}
			return text(fmt.Sprintf("moved %s to %s / %s, position %d", label, c.boardName(ctx, bid), statusName(st), pos)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "archive_task", Description: "Archive a task (hidden from the board, restorable in the admin)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in taskRef) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			if err := c.call(ctx, http.MethodPost, "/api/admin/task/archive", obj{"id": id}, nil); err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("archived #%d", id)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "add_comment", Description: "Add a comment to a task (author = the signed-in account)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in commentIn) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(in.Body) == "" {
				return nil, nil, errors.New("comment body is empty")
			}
			var r obj
			if err := c.call(ctx, http.MethodPost, "/api/admin/task/comment/add", obj{"comment": obj{"taskId": id, "body": in.Body}}, &r); err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("comment added to #%d", id)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "upload_file", Description: "Upload a local file (image, PDF, any document) to the team's files library and, if a task is given, attach it to the task. Returns the file id and a link."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in uploadIn) (*mcp.CallToolResult, any, error) {
			taskID := 0
			if in.Task != "" {
				id, err := c.resolveTask(ctx, in.Task)
				if err != nil {
					return nil, nil, err
				}
				taskID = id
			}
			f, err := c.uploadFile(ctx, in.Path, in.FileName)
			if err != nil {
				return nil, nil, err
			}
			fid := num(f, "id")
			msg := "uploaded " + fileLine(f)
			if taskID > 0 {
				if err := c.call(ctx, http.MethodPost, "/api/admin/files/task/attach", obj{"fileId": fid, "taskId": taskID}, nil); err != nil {
					return nil, nil, fmt.Errorf("uploaded as file %d but attaching to #%d failed: %w", fid, taskID, err)
				}
				msg += fmt.Sprintf("\nattached to #%d", taskID)
			}
			return text(msg), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "attach_file", Description: "Attach an already uploaded library file to a task."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileTaskIn) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			if err := c.call(ctx, http.MethodPost, "/api/admin/files/task/attach", obj{"fileId": in.FileID, "taskId": id}, nil); err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("file %d attached to #%d", in.FileID, id)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "detach_file", Description: "Remove a library file from a task (the file itself stays in the library)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileTaskIn) (*mcp.CallToolResult, any, error) {
			id, err := c.resolveTask(ctx, in.Task)
			if err != nil {
				return nil, nil, err
			}
			if err := c.call(ctx, http.MethodPost, "/api/admin/files/task/detach", obj{"fileId": in.FileID, "taskId": id}, nil); err != nil {
				return nil, nil, err
			}
			return text(fmt.Sprintf("file %d detached from #%d", in.FileID, id)), nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "get_file_link", Description: "Get a fresh (short-lived) link to a library file.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in fileIn) (*mcp.CallToolResult, any, error) {
			var r obj
			if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/api/admin/files/%d", in.FileID), nil, &r); err != nil {
				return nil, nil, err
			}
			f := sub(r, "file")
			msg := fileLine(f)
			if exp := str(f, "urlsExpireAt"); exp != "" {
				msg += "\nlink valid until " + minute(exp)
			}
			return text(msg), nil, nil
		})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
