package taskremind

import (
	"database/sql"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

func TestDigestGroups(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Warsaw")
	today := time.Date(2026, 12, 18, 0, 0, 0, 0, loc)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	tasks := []entity.TaskDigestTask{
		{Ticker: "PRD-28", Title: "a", DueDate: day(16)},
		{Ticker: "DES-6", Title: "b", DueDate: day(18)},
		{Ticker: "MKT-4", Title: "c", DueDate: day(18)},
		{Ticker: "PRD-31", Title: "d", DueDate: day(19)},
	}
	groups, summary := DigestGroups(today, loc, tasks)
	if len(groups) != 3 || groups[0].Name != "overdue" || !groups[0].Red || groups[1].Count != "2" || groups[2].Rows[0].Ticker != "PRD-31" {
		t.Fatalf("groups %+v", groups)
	}
	if len(summary) != 2 || summary[0] != "1 overdue" || summary[1] != "2 today" {
		t.Fatalf("summary %v", summary)
	}
	if groups[0].Rows[0].Note != "dec 16" {
		t.Fatalf("note %q", groups[0].Rows[0].Note)
	}
}

func TestInboxGroup(t *testing.T) {
	items := []entity.TaskInboxItem{
		{TaskTicker: "DES-6", Actor: "ya", Kind: entity.TaskInboxAssigned},
		{TaskTicker: "DES-6", Actor: "vi", Kind: entity.TaskInboxComment, ReadAt: sql.NullTime{Valid: true, Time: time.Now()}},
		{TaskTicker: "DES-19", Actor: "vi", Kind: entity.TaskInboxBlockerDone, RefTicker: "DEV-12"},
	}
	g, ok := InboxGroup(items, 2)
	if !ok || len(g.Rows) != 2 || g.Rows[0].Title != "ya assigned you" || g.Rows[1].Title != "vi closed blocker DEV-12" || g.Count != "2 unread" {
		t.Fatalf("%+v %v", g, ok)
	}
	if _, ok := InboxGroup(nil, 0); ok {
		t.Fatal("empty inbox made a block")
	}
}

func TestTaskLinkStyles(t *testing.T) {
	original := platformurl.WorkspaceStyle
	t.Cleanup(func() { platformurl.WorkspaceStyle = original })
	w := &Worker{base: "beta.lekalo.studio"}
	team := tenant.Team{Slug: "grbpwr"}

	platformurl.WorkspaceStyle = platformurl.SubdomainStyle
	if got := w.taskLink(team, ""); got != "https://grbpwr.beta.lekalo.studio/tasks" {
		t.Fatalf("subdomain digest link = %q", got)
	}
	platformurl.WorkspaceStyle = platformurl.PathStyle
	if got := w.taskLink(team, "DES/1"); got != "https://beta.lekalo.studio/grbpwr/tasks/DES%2F1" {
		t.Fatalf("path task link = %q", got)
	}
}
