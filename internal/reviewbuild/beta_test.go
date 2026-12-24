package reviewbuild

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func TestDeploymentCommit(t *testing.T) {
	full := strings.Repeat("a", 40)
	for _, tc := range []struct{ built, deployed, want string }{
		{"unknown", full, full}, {"", full, full}, {full[:8], full, full}, {full, "", full},
		{"unknown", "", "unknown"}, {"unknown", full[:12], "unknown"},
		{full, "${_self.COMMIT_HASH}", "unknown"}, {full, strings.Repeat("b", 40), "unknown"},
	} {
		if got := DeploymentCommit(tc.built, tc.deployed); got != tc.want {
			t.Errorf("DeploymentCommit(%q, %q) = %q, want %q", tc.built, tc.deployed, got, tc.want)
		}
	}
}

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVerifyBeta(t *testing.T) {
	web := strings.Repeat("a", 40)
	api := strings.Repeat("b", 40)
	deployed := web
	branch := "feat/TCY-7-beta"
	title := "[TCY-7] Change filter"
	base := "beta"
	b := New(api[:8])
	b.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected auth")
		}
		var body string
		switch r.URL.Host {
		case "api.github.com":
			repo := "grbpwr-admin-client"
			commit := web
			if strings.Contains(r.URL.Path, "grbpwr-manager") {
				repo = "grbpwr-manager"
				commit = api
			}
			body = fmt.Sprintf(`{"merged":true,"title":%q,"merge_commit_sha":%q,"base":{"ref":%q,"repo":{"full_name":"jekabolt/%s"}},"head":{"ref":%q,"repo":{"full_name":"jekabolt/%s"}}}`, title, commit, base, repo, branch, repo)
		case "beta.lekalo.studio":
			body = fmt.Sprintf(`{"commit":%q}`, deployed)
		default:
			t.Fatal("unexpected host")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	urls := []string{"https://github.com/jekabolt/grbpwr-manager/pull/42", "https://github.com/jekabolt/grbpwr-admin-client/pull/7"}
	check := func(want bool, refs []string) {
		t.Helper()
		_, err := b.Verify(t.Context(), "TCY-7", refs)
		if (err == nil) != want {
			t.Fatalf("expected success %v, got %v", want, err)
		}
	}
	check(true, urls)
	check(false, []string{urls[0], urls[0]})
	check(false, []string{urls[0] + "?suffix"})
	check(false, []string{"https://example.com/jekabolt/grbpwr-manager/pull/42"})
	deployed = api
	check(false, urls)
	deployed = web
	base = "master"
	check(false, urls)
	base = "beta"
	title = "[TCY-71] Change filter"
	check(false, urls)
	title = "[TCY-7] Change filter"
	branch = "feat/TCY-71"
	check(false, urls)
	branch = "feat/TCY-7"
	b.apiCommit = "unknown"
	check(false, urls)
}
