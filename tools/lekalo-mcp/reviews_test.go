package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReviewSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Grpc-Metadata-X-Team") != "pilot" {
			t.Errorf("unexpected request %s", r.URL)
		}
		var body string
		switch r.URL.Path {
		case "/api/admin/task-by-ticker/DEV-1":
			body = `{"id":42}`
		case "/api/admin/task/reviews":
			body = `{"reviews":[{"ticker":"DEV-1","reviewer":"qa","result":"passed","attempt":1}]}`
		case "/api/admin/task/list":
			body = `{"total":1,"tasks":[{"ticker":"DEV-1","id":42,"status":"TASK_STATUS_REVIEW","task":{"title":"filter","assignees":["dev"]},"links":[{"taskId":8,"title":"blocked","kind":"TASK_LINK_KIND_BLOCKED_BY","status":"TASK_STATUS_TODO"}]}]}`
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := newClient(srv.URL, "pilot")
	c.teamTok = "fixture"
	c.teamUntil = time.Now().Add(time.Hour)
	id, err := c.resolveTask(t.Context(), "dev-1")
	if err != nil || id != 42 {
		t.Fatalf("resolver: %d %v", id, err)
	}
	got, err := c.summary(t.Context())
	if err != nil || !strings.Contains(got, "QA history only") || !strings.Contains(got, "blocked by #8") || !strings.Contains(got, "@dev") {
		t.Fatalf("summary: %s %v", got, err)
	}
}
