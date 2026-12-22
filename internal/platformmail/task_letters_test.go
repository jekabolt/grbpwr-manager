package platformmail

import (
	"strings"
	"testing"
)

func TestRenderTaskLetters(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	groups := []TaskGroup{
		{Name: "overdue", Count: "1", Red: true, Rows: []TaskLine{{Ticker: "PRD-28", Title: "образец <брюк>", Note: "dec 16"}}},
		{Name: "inbox", Count: "2 unread", Rows: []TaskLine{{Ticker: "DES-6", Title: "ya assigned you"}}},
	}
	m, err := tpl.render(KindTaskDigest, Payload{Link: "https://grbpwr.beta.lekalo.studio/tasks", TeamName: "grbpwr", Event: "1 overdue", Groups: groups}, "beta.lekalo.studio")
	if err != nil {
		t.Fatal(err)
	}
	if m.Subject != "grbpwr · 1 overdue" {
		t.Fatalf("subject %q", m.Subject)
	}
	for _, want := range []string{"OVERDUE", "PRD-28", "образец &lt;брюк&gt;", "dec 16", "2 unread", "ya assigned you", "OPEN TASKS", "#b42323"} {
		if !strings.Contains(m.HTML, want) {
			t.Fatalf("html lacks %q", want)
		}
	}
	if !strings.Contains(m.Text, "PRD-28  образец <брюк>  · dec 16") || !strings.Contains(m.Text, "OPEN TASKS: https://grbpwr.beta.lekalo.studio/tasks") {
		t.Fatalf("text:\n%s", m.Text)
	}
	d, err := tpl.render(KindTaskDue, Payload{Link: "https://x/tasks/DES-6", Event: "DES-6 дизайн папки", Groups: groups[:1]}, "b")
	if err != nil || d.Subject != "due tomorrow · DES-6 дизайн папки" || !strings.Contains(d.HTML, "OPEN TASK<") {
		t.Fatalf("due: %q %v", d.Subject, err)
	}
	if _, err := tpl.render(KindTaskDigest, Payload{Link: "x", Event: "e"}, "b"); err == nil {
		t.Fatal("a digest without tasks rendered")
	}
}
