// Package taskremind mails task reminders through the platform outbox: once a day a member's
// digest (overdue, due today and tomorrow, unread inbox lines) and, in the afternoon, a reminder for
// each task due tomorrow. task_notice_sent makes every letter go once, across ticks and replicas.
package taskremind

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/dependency"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/health"
	"github.com/jekabolt/grbpwr-manager/internal/platformmail"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/saferun"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

const (
	workerInterval = 15 * time.Minute
	tickTimeout    = time.Minute
	inboxRows      = 5
	noticeDigest   = "digest"
	noticeDue      = "due"
)

// Config: Enabled switches the letters on; DigestHour and DueHour are local hours (Timezone) from
// which the day's digest and the due-tomorrow reminders go.
type Config struct {
	Enabled    bool   `mapstructure:"enabled"`
	DigestHour int    `mapstructure:"digest_hour"`
	DueHour    int    `mapstructure:"due_hour"`
	Timezone   string `mapstructure:"timezone"`
}

// DefaultConfig: off; digest at 8, due reminders at 15, Warsaw time.
func DefaultConfig() Config {
	return Config{DigestHour: 8, DueHour: 15, Timezone: "Europe/Warsaw"}
}

// Outbox is the platform side: member addresses and the letter queue.
type Outbox interface {
	MemberEmails(ctx context.Context, teamID int64, handles []string) (map[string]string, error)
	EnqueueTaskLetter(ctx context.Context, teamID int64, to, template string, payload []byte) error
}

// Worker is the reminder loop.
type Worker struct {
	tasks   dependency.Tasks
	out     Outbox
	c       Config
	loc     *time.Location
	base    string
	teams   func(context.Context, func(context.Context) bool) bool
	stop    context.CancelFunc
	wg      sync.WaitGroup
	tracker health.Tracker
	now     func() time.Time
}

// Name implements health.Reporter.
func (w *Worker) Name() string { return "taskremind" }

// LastSuccess implements health.Reporter.
func (w *Worker) LastSuccess() time.Time { return w.tracker.LastSuccess() }

// New builds the worker; base is the platform's base domain.
func New(c Config, tasks dependency.Tasks, out Outbox, base string) (*Worker, error) {
	d := DefaultConfig()
	if c.Timezone == "" {
		c.Timezone = d.Timezone
	}
	if c.DigestHour < 0 || c.DigestHour > 23 {
		c.DigestHour = d.DigestHour
	}
	if c.DueHour <= 0 || c.DueHour > 23 {
		c.DueHour = d.DueHour
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return nil, fmt.Errorf("taskremind: timezone %q: %w", c.Timezone, err)
	}
	return &Worker{tasks: tasks, out: out, c: c, loc: loc, base: base, now: time.Now}, nil
}

// SetTeamLoop makes one tick visit every team. Call before Start.
func (w *Worker) SetTeamLoop(loop func(context.Context, func(context.Context) bool) bool) {
	w.teams = loop
}

// Start runs the loop until Stop.
func (w *Worker) Start(ctx context.Context) {
	ctx, w.stop = context.WithCancel(ctx)
	w.wg.Go(func() {
		t := time.NewTicker(workerInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				w.Tick(ctx)
			case <-ctx.Done():
				return
			}
		}
	})
}

// Stop ends the loop and waits for an in-flight tick.
func (w *Worker) Stop() {
	if w.stop != nil {
		w.stop()
		w.wg.Wait()
	}
}

// Tick visits every team (or the context's own team without a team loop).
func (w *Worker) Tick(ctx context.Context) bool {
	var ok bool
	if w.teams == nil {
		ok = w.TeamTick(ctx)
	} else {
		ok = w.teams(ctx, w.TeamTick)
	}
	if ok {
		w.tracker.MarkSuccess()
	}
	return ok
}

// TeamTick queues the letters due now for the team in ctx.
func (w *Worker) TeamTick(ctx context.Context) bool {
	defer saferun.Recover(ctx, "taskremind")
	if !w.c.Enabled || w.out == nil {
		return true
	}
	team, ok := tenant.From(ctx)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, tickTimeout)
	defer cancel()

	now := w.now().In(w.loc)
	if now.Hour() < w.c.DigestHour {
		return true
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, w.loc)
	// due_date is a UTC DATETIME the board writes as a day at midnight: the window ends after tomorrow.
	until := time.Date(now.Year(), now.Month(), now.Day()+2, 0, 0, 0, 0, time.UTC)
	people, err := w.tasks.ListTaskReminderPeople(ctx, until)
	if err != nil {
		return w.fail(ctx, err)
	}
	if len(people) == 0 {
		return true
	}
	handles := make([]string, len(people))
	for i, p := range people {
		handles[i] = p.Username
	}
	emails, err := w.out.MemberEmails(ctx, team.ID, handles)
	if err != nil {
		return w.fail(ctx, err)
	}
	link := w.taskLink(team, "")
	ok = true
	for _, p := range people {
		to := emails[p.Username]
		if to == "" {
			continue
		}
		tasks, err := w.tasks.ListTasksDueBefore(ctx, p.Username, until)
		if err != nil {
			ok = w.fail(ctx, err)
			continue
		}
		if !w.digest(ctx, team, p, to, link, today, tasks) {
			ok = false
		}
		if now.Hour() >= w.c.DueHour && !w.dueTomorrow(ctx, team, p, to, today, tasks) {
			ok = false
		}
	}
	return ok
}

func (w *Worker) digest(ctx context.Context, team tenant.Team, p entity.TaskReminderPerson, to, link string, today time.Time, tasks []entity.TaskDigestTask) bool {
	key := today.Format(time.DateOnly)
	fresh, err := w.tasks.MarkTaskNoticeSent(ctx, p.Id, noticeDigest, key)
	if err != nil || !fresh {
		return err == nil || w.fail(ctx, err)
	}
	groups, summary := DigestGroups(today, w.loc, tasks)
	items, unread, err := w.tasks.ListTaskInbox(ctx, p.Username, 50)
	if err != nil {
		_ = w.tasks.UnmarkTaskNoticeSent(ctx, p.Id, noticeDigest, key)
		return w.fail(ctx, err)
	}
	if g, ok := InboxGroup(items, unread); ok {
		groups = append(groups, g)
		summary = append(summary, strconv.Itoa(unread)+" unread")
	}
	if len(groups) == 0 {
		return true
	}
	return w.send(ctx, team, p, to, platformmail.KindTaskDigest, noticeDigest, key, platformmail.Payload{
		Link: link, TeamName: team.Name, Slug: team.Slug, Event: strings.Join(summary, ", "), Groups: groups})
}

func (w *Worker) dueTomorrow(ctx context.Context, team tenant.Team, p entity.TaskReminderPerson, to string, today time.Time, tasks []entity.TaskDigestTask) bool {
	tomorrow := today.AddDate(0, 0, 1).Format(time.DateOnly)
	ok := true
	for _, t := range tasks {
		if dueDay(t.DueDate, w.loc) != tomorrow {
			continue
		}
		key := strconv.Itoa(t.Id) + ":" + tomorrow
		fresh, err := w.tasks.MarkTaskNoticeSent(ctx, p.Id, noticeDue, key)
		if err != nil {
			ok = w.fail(ctx, err)
			continue
		}
		if !fresh {
			continue
		}
		g := platformmail.TaskGroup{Name: "due tomorrow", Count: shortDay(t.DueDate, w.loc),
			Rows: []platformmail.TaskLine{{Ticker: t.Ticker, Title: t.Title, Note: string(t.Status)}}}
		if !w.send(ctx, team, p, to, platformmail.KindTaskDue, noticeDue, key, platformmail.Payload{
			Link: w.taskLink(team, t.Ticker), TeamName: team.Name, Slug: team.Slug,
			Event: strings.TrimSpace(t.Ticker + " " + t.Title), Groups: []platformmail.TaskGroup{g}}) {
			ok = false
		}
	}
	return ok
}

func (w *Worker) taskLink(team tenant.Team, ticker string) string {
	return platformurl.Workspace(w.base, team.Slug, platformurl.Path("tasks", ticker), nil, "")
}

func (w *Worker) send(ctx context.Context, team tenant.Team, p entity.TaskReminderPerson, to, kind, notice, key string, pl platformmail.Payload) bool {
	b, err := json.Marshal(pl)
	if err == nil {
		err = w.out.EnqueueTaskLetter(ctx, team.ID, to, kind, b)
	}
	if err != nil {
		_ = w.tasks.UnmarkTaskNoticeSent(ctx, p.Id, notice, key)
		return w.fail(ctx, err)
	}
	return true
}

func (w *Worker) fail(ctx context.Context, err error) bool {
	w.tracker.MarkError(err)
	slog.Default().ErrorContext(ctx, "taskremind", slog.String("err", err.Error()))
	return false
}

// DigestGroups splits a person's open tasks into overdue / today / tomorrow blocks and the subject
// parts ("1 overdue", "2 today").
func DigestGroups(today time.Time, loc *time.Location, tasks []entity.TaskDigestTask) ([]platformmail.TaskGroup, []string) {
	d0 := today.Format(time.DateOnly)
	d1 := today.AddDate(0, 0, 1).Format(time.DateOnly)
	over := platformmail.TaskGroup{Name: "overdue", Red: true}
	now := platformmail.TaskGroup{Name: "today"}
	next := platformmail.TaskGroup{Name: "tomorrow"}
	for _, t := range tasks {
		row := platformmail.TaskLine{Ticker: t.Ticker, Title: t.Title, Note: shortDay(t.DueDate, loc)}
		switch day := dueDay(t.DueDate, loc); {
		case day < d0:
			over.Rows = append(over.Rows, row)
		case day == d0:
			now.Rows = append(now.Rows, row)
		case day == d1:
			next.Rows = append(next.Rows, row)
		}
	}
	var groups []platformmail.TaskGroup
	var summary []string
	for _, g := range []platformmail.TaskGroup{over, now, next} {
		if len(g.Rows) == 0 {
			continue
		}
		g.Count = strconv.Itoa(len(g.Rows))
		groups = append(groups, g)
		if g.Name != "tomorrow" {
			summary = append(summary, g.Count+" "+g.Name)
		}
	}
	return groups, summary
}

// InboxGroup is the digest's block of unread inbox lines (at most inboxRows).
func InboxGroup(items []entity.TaskInboxItem, unread int) (platformmail.TaskGroup, bool) {
	g := platformmail.TaskGroup{Name: "inbox", Count: strconv.Itoa(unread) + " unread"}
	for _, it := range items {
		if it.ReadAt.Valid || len(g.Rows) == inboxRows {
			continue
		}
		g.Rows = append(g.Rows, platformmail.TaskLine{Ticker: it.TaskTicker, Title: inboxLine(it)})
	}
	return g, unread > 0 && len(g.Rows) > 0
}

func inboxLine(it entity.TaskInboxItem) string {
	switch it.Kind {
	case entity.TaskInboxAssigned:
		return it.Actor + " assigned you"
	case entity.TaskInboxComment:
		return it.Actor + " commented"
	case entity.TaskInboxMention:
		return it.Actor + " mentioned you"
	case entity.TaskInboxBlockerDone:
		return it.Actor + " closed blocker " + it.RefTicker
	}
	return it.Actor
}

func dueDay(t time.Time, loc *time.Location) string { return t.In(loc).Format(time.DateOnly) }

func shortDay(t time.Time, loc *time.Location) string {
	return strings.ToLower(t.In(loc).Format("Jan 2"))
}
