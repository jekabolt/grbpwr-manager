package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheckTicket(t *testing.T) {
	for _, tc := range []struct {
		name string
		task string
		ok   bool
	}{
		{"active", `{"ticker":"TCY-7","id":9,"status":"TASK_STATUS_IN_PROGRESS"}`, true},
		{"review", `{"ticker":"TCY-7","id":9,"status":"TASK_STATUS_REVIEW"}`, true},
		{"done", `{"ticker":"TCY-7","id":9,"status":"TASK_STATUS_DONE"}`, false},
		{"archived", `{"ticker":"TCY-7","id":9,"status":"TASK_STATUS_TODO","archivedAt":"2026-01-01T00:00:00Z"}`, false},
		{"unknown", `{"ticker":"TCY-7","id":9}`, false},
		{"renamed", `{"ticker":"OTHER-7","id":9,"status":"TASK_STATUS_TODO"}`, false},
		{"different", `{"ticker":"TCY-7","id":10,"status":"TASK_STATUS_TODO"}`, false},
		{"missing", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Grpc-Metadata-X-Team") != "pilot" {
					t.Errorf("wrong scope or method")
				}
				switch r.URL.Path {
				case "/api/admin/task-by-ticker/TCY-7":
					_, _ = fmt.Fprint(w, `{"id":9}`)
				case "/api/admin/task/9":
					_, _ = fmt.Fprintf(w, `{"task":%s}`, tc.task)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			c := newClient(srv.URL, "pilot")
			c.teamTok = "fixture"
			c.teamUntil = time.Now().Add(time.Hour)
			err := c.checkTicket(t.Context(), "TCY-7")
			if (err == nil) != tc.ok {
				t.Fatalf("expected ok=%t, got error %v", tc.ok, err)
			}
		})
	}
}
