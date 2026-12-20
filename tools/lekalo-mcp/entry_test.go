package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAccountEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/workspace/enter" || r.Method != "POST" || r.Header.Get("Grpc-Metadata-X-Team") != "" || r.Header.Get("Grpc-Metadata-Authorization") != "Bearer fixture" {
			t.Error("unexpected account request")
		}
		var body struct {
			TeamSlug string `json:"team_slug"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.TeamSlug != "studio" {
			t.Error("missing workspace selection")
		}
		_, _ = w.Write([]byte(`{"token":"child","team":{"slug":"studio"}}`))
	}))
	defer srv.Close()
	c := newClient(srv.URL, "studio")
	got, err := c.enterWorkspace(t.Context(), "fixture")
	if err != nil || got != "child" {
		t.Fatalf("workspace entry: %v", err)
	}
	if cached, err := c.teamToken(t.Context(), false); err != nil || cached != got {
		t.Fatal("missing cached workspace session")
	}
}
