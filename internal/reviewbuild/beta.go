// Package reviewbuild verifies deployed pull requests for the first beta workspace.
// Requests only go to fixed public hosts and contain no board data or credentials.
package reviewbuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	pullURL        = regexp.MustCompile(`^https://github\.com/jekabolt/(grbpwr-admin-client|grbpwr-manager)/pull/([1-9][0-9]{0,8})$`)
	sha            = regexp.MustCompile(`^[0-9a-f]{40}$`)
	shortSHA       = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	ticket         = regexp.MustCompile(`^[A-Z][A-Z0-9]{0,7}-[1-9][0-9]{0,8}$`)
	ErrInvalid     = errors.New("invalid or unmerged PR, branch, or title")
	ErrUnavailable = errors.New("deployment is missing or cannot be verified")
)

type Beta struct {
	apiCommit string
	client    *http.Client
}

// DeploymentCommit uses the App Platform runtime binding ${_self.COMMIT_HASH}.
// Docker builds may lack git metadata. Never certify a conflict or a malformed binding.
func DeploymentCommit(built, deployed string) string {
	if deployed == "" {
		return built
	}
	if !sha.MatchString(deployed) {
		return "unknown"
	}
	if built != "" && built != "unknown" && (!shortSHA.MatchString(built) || !strings.HasPrefix(deployed, built)) {
		return "unknown"
	}
	return deployed
}

func New(apiCommit string) *Beta {
	return &Beta{apiCommit: apiCommit, client: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (b *Beta) read(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := b.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v) != nil {
		return ErrUnavailable
	}
	return nil
}

type pull struct {
	Merged     bool   `json:"merged"`
	Commit     string `json:"merge_commit_sha"`
	Title      string
	Head, Base struct {
		Ref  string
		Repo struct {
			FullName string `json:"full_name"`
		}
	}
}

func matches(p pull, repo, ticker string) bool {
	if !ticket.MatchString(ticker) || !p.Merged || !sha.MatchString(p.Commit) || p.Base.Ref != "beta" ||
		p.Base.Repo.FullName != "jekabolt/"+repo || p.Head.Repo.FullName != p.Base.Repo.FullName ||
		!strings.HasPrefix(p.Title, "["+ticker+"] ") || strings.TrimSpace(strings.TrimPrefix(p.Title, "["+ticker+"] ")) == "" {
		return false
	}
	_, part, ok := strings.Cut(p.Head.Ref, "/")
	return ok && (part == ticker || strings.HasPrefix(part, ticker+"-"))
}

// A single final PR per component is supported in the pilot. Require that exact version
// so later deployments, reverts and preview builds cannot certify a stale handoff.
func (b *Beta) Verify(ctx context.Context, ticker string, urls []string) (string, error) {
	if len(urls) < 1 || len(urls) > 2 || !ticket.MatchString(ticker) {
		return "", ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	seen := map[string]bool{}
	var commits []string
	for _, url := range urls {
		parts := pullURL.FindStringSubmatch(url)
		if parts == nil || seen[parts[1]] {
			return "", ErrInvalid
		}
		repo := parts[1]
		seen[repo] = true
		var p pull
		if err := b.read(ctx, "https://api.github.com/repos/jekabolt/"+repo+"/pulls/"+parts[2], &p); err != nil {
			return "", err
		}
		if !matches(p, repo, ticker) {
			return "", ErrInvalid
		}
		live := b.apiCommit
		if repo == "grbpwr-admin-client" {
			var web struct{ Commit string }
			if err := b.read(ctx, "https://beta.lekalo.studio/build-revision.json?revision="+p.Commit, &web); err != nil {
				return "", err
			}
			if !sha.MatchString(web.Commit) {
				return "", ErrUnavailable
			}
			live = web.Commit
		}
		if !shortSHA.MatchString(live) || !strings.HasPrefix(p.Commit, live) {
			return "", ErrUnavailable
		}
		commits = append(commits, fmt.Sprintf("%s@%s", repo, p.Commit))
	}
	sort.Strings(commits)
	return strings.Join(commits, ","), nil
}
