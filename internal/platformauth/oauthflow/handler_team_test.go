package oauthflow

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// teamSide is fakeFlow's TeamFlow: the teams by address, the live join link, what the
// completions were called with and what they answer.
type teamSide struct {
	teams    map[string]tenant.Team
	teamErr  error
	link     string
	linkErr  error
	state    string
	onTeam   []teamCall
	joins    []joinCall
	linkUses int
}

type teamCall struct {
	slug string
	in   platformstore.ProviderSignIn
}

type joinCall struct {
	slug, link, terms string
	in                platformstore.ProviderSignIn
}

func (f *fakeFlow) OAuthTeam(_ context.Context, slug string) (tenant.Team, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.team.teamErr != nil {
		return tenant.Team{}, f.team.teamErr
	}
	t, ok := f.team.teams[slug]
	if !ok {
		return tenant.Team{}, tenant.ErrNotFound
	}
	return t, nil
}

func (f *fakeFlow) OAuthJoinLink(_ context.Context, teamID int64, link string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.team.linkUses++
	if f.team.linkErr != nil {
		return f.team.linkErr
	}
	if teamID != 7 || link != f.team.link {
		return platformstore.ErrJoinLinkInvalid
	}
	return nil
}

func (f *fakeFlow) CompleteProviderSignInOnTeam(_ context.Context, slug string, in platformstore.ProviderSignIn) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.team.onTeam = append(f.team.onTeam, teamCall{slug: slug, in: in})
	if f.key != "" {
		return "", f.key
	}
	return f.code, ""
}

func (f *fakeFlow) JoinWithProvider(_ context.Context, slug, link, terms string, in platformstore.ProviderSignIn) (string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.team.joins = append(f.team.joins, joinCall{slug: slug, link: link, terms: terms, in: in})
	if f.key != "" {
		return "", "", f.key
	}
	return f.code, f.team.state, ""
}

func newTeamRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, true, true)
	r.flow.team = teamSide{
		teams: map[string]tenant.Team{
			"acme":  {ID: 7, Slug: "acme", Status: tenant.StatusActive},
			"other": {ID: 8, Slug: "other", Status: tenant.StatusActive},
		},
		link:  "join-link-value",
		state: string(platformstore.JoinPending),
	}
	return r
}

const joinBody = "target=join_link&team=acme&link=join-link-value&terms_accepted=true"

// The start of a team-address flow: the team by its address, the origin against that team's host
// only, then (a join link) the link and the terms. Every refusal writes no row and sets no cookie.
func TestTeamStart(t *testing.T) {
	r := newTeamRig(t)
	cases := []struct {
		name, body, origin string
		want               int
		wantFragment       string // a 303 to the result page instead of the provider
	}{
		{"signin on its team host", "target=signin&team=acme", acmeOrigin, http.StatusSeeOther, ""},
		{"signin, team in capitals", "target=signin&team=ACME", acmeOrigin, http.StatusSeeOther, ""},
		{"signin from root naming a team", "target=signin&team=acme", rootOrigin, http.StatusForbidden, ""},
		{"signin from another team's host", "target=signin&team=acme", "https://other.beta.lekalo.studio", http.StatusForbidden, ""},
		{"signin from a foreign site", "target=signin&team=acme", "https://evil.example", http.StatusForbidden, ""},
		{"signin from a deeper subdomain", "target=signin&team=acme", "https://x.acme.beta.lekalo.studio", http.StatusForbidden, ""},
		{"signin over http", "target=signin&team=acme", "http://acme.beta.lekalo.studio", http.StatusForbidden, ""},
		{"signin naming no team", "target=signin&team=ghost", "https://ghost.beta.lekalo.studio", http.StatusForbidden, ""},
		{"signin, team not a host label", "target=signin&team=acme.evil.example", acmeOrigin, http.StatusBadRequest, ""},
		{"join on its team host", joinBody, acmeOrigin, http.StatusSeeOther, ""},
		{"join from root", joinBody, rootOrigin, http.StatusForbidden, ""},
		{"join from another team", joinBody, "https://other.beta.lekalo.studio", http.StatusForbidden, ""},
		{"join without origin", joinBody, "", http.StatusForbidden, ""},
		{"join without team", "target=join_link&link=join-link-value&terms_accepted=true", acmeOrigin, http.StatusBadRequest, ""},
		{"join without link", "target=join_link&team=acme&terms_accepted=true", acmeOrigin, http.StatusBadRequest, ""},
		{"join without terms", "target=join_link&team=acme&link=join-link-value", acmeOrigin, http.StatusBadRequest, ""},
		{"join, terms false", "target=join_link&team=acme&link=join-link-value&terms_accepted=false", acmeOrigin, http.StatusBadRequest, ""},
		{"join, dead link", "target=join_link&team=acme&link=old-link&terms_accepted=true", acmeOrigin, http.StatusSeeOther, "error=expired"},
		{"join, other team's name for this link", "target=join_link&team=other&link=join-link-value&terms_accepted=true",
			"https://other.beta.lekalo.studio", http.StatusSeeOther, "error=expired"},
	}
	for _, c := range cases {
		before, uses := len(r.flow.created), r.flow.team.linkUses
		rec, cookie := r.start(t, "google", c.body, c.origin)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d (%q)", c.name, rec.Code, c.want, rec.Body.String())
			continue
		}
		made := len(r.flow.created) - before
		if c.wantFragment != "" {
			wantResult(t, rec, c.wantFragment)
		}
		if c.want == http.StatusSeeOther && c.wantFragment == "" {
			if made != 1 || cookie == nil {
				t.Errorf("%s: %d rows, cookie %v", c.name, made, cookie != nil)
			}
			continue
		}
		if made != 0 || cookie != nil {
			t.Errorf("%s: refused start made %d rows (cookie %v)", c.name, made, cookie != nil)
		}
		if c.want == http.StatusForbidden && r.flow.team.linkUses != uses {
			t.Errorf("%s: a refused origin reached the join link", c.name)
		}
	}
}

// The row of a team-address start: the team's own slug from the directory (never the form's
// spelling), the join link and the terms version only on a join link.
func TestTeamStartRow(t *testing.T) {
	r := newTeamRig(t)
	if rec, _ := r.start(t, "google", "target=signin&team=ACME", acmeOrigin); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	if row := r.flow.lastCreated(t); row.Target != platformstore.OAuthTargetSignIn || row.ReturnSlug != "acme" ||
		row.JoinLink != "" || row.TermsVersion != "" || row.LinkUserID != 0 || row.InviteHash != "" {
		t.Fatalf("signin row %+v", row)
	}
	if rec, _ := r.start(t, "apple", joinBody, acmeOrigin); rec.Code != http.StatusSeeOther {
		t.Fatalf("join start: %d", rec.Code)
	}
	if row := r.flow.lastCreated(t); row.Target != platformstore.OAuthTargetJoinLink || row.ReturnSlug != "acme" ||
		row.JoinLink != "join-link-value" || row.TermsVersion != "2026-11" || row.Provider != "apple" {
		t.Fatalf("join row %+v", row)
	}
	// A plain root sign-in keeps its row as before: no team.
	if rec, _ := r.start(t, "google", "target=signin", rootOrigin); rec.Code != http.StatusSeeOther {
		t.Fatalf("root start: %d", rec.Code)
	}
	if row := r.flow.lastCreated(t); row.ReturnSlug != "" {
		t.Fatalf("root row carries a team: %+v", row)
	}
}

func TestTeamStartLookupFails(t *testing.T) {
	r := newTeamRig(t)
	r.flow.team.teamErr = errors.New("db down")
	rec, cookie := r.start(t, "google", "target=signin&team=acme", acmeOrigin)
	wantResult(t, rec, "error=try_again")
	r.flow.team.teamErr = nil
	r.flow.team.linkErr = errors.New("db down")
	rec2, cookie2 := r.start(t, "google", joinBody, acmeOrigin)
	wantResult(t, rec2, "error=try_again")
	if cookie != nil || cookie2 != nil || len(r.flow.created) != 0 {
		t.Fatal("a failed lookup started a flow")
	}
}

// The callback of a sign-in on a team's address goes to the team completion with the row's slug,
// and lands on the root result page like any sign-in.
func TestTeamSignInFlow(t *testing.T) {
	r := newTeamRig(t)
	rec, cookie := r.start(t, "google", "target=signin&team=acme", acmeOrigin)
	code, state := r.authorize(t, rec.Header().Get("Location"))
	wantResult(t, r.serve(googleCallback(code, state, cookie)), "code="+r.flow.code)
	if len(r.flow.team.onTeam) != 1 || len(r.flow.signIns) != 0 || len(r.flow.team.joins) != 0 {
		t.Fatalf("completions: %d on team, %d plain, %d joins", len(r.flow.team.onTeam), len(r.flow.signIns), len(r.flow.team.joins))
	}
	if c := r.flow.team.onTeam[0]; c.slug != "acme" || c.in.Subject != "subject-1" {
		t.Fatalf("team completion %+v", c)
	}
	// Replay: spent.
	wantResult(t, r.serve(googleCallback(code, state, cookie)), "error=expired")
	if len(r.flow.team.onTeam) != 1 {
		t.Fatal("a replayed callback completed twice")
	}
	for _, key := range []string{"disabled", "account_deleted", "use_password", "unverified"} {
		r.flow.key = key
		rec, cookie := r.start(t, "google", "target=signin&team=acme", acmeOrigin)
		code, state := r.authorize(t, rec.Header().Get("Location"))
		wantResult(t, r.serve(googleCallback(code, state, cookie)), "error="+key)
	}
}

// The callback of a join link: the row's slug, link and terms; the result adds the join state.
func TestJoinLinkFlow(t *testing.T) {
	r := newTeamRig(t)
	for _, st := range []string{"pending", "joined", "already_member", "", "weird"} {
		r.flow.team.state = st
		rec, cookie := r.start(t, "google", joinBody, acmeOrigin)
		code, state := r.authorize(t, rec.Header().Get("Location"))
		want := "code=" + r.flow.code
		if st == "pending" || st == "joined" || st == "already_member" {
			want += "&join=" + st
		}
		wantResult(t, r.serve(googleCallback(code, state, cookie)), want)
		// A repeated return of the same flow completes nothing more.
		wantResult(t, r.serve(googleCallback(code, state, cookie)), "error=expired")
	}
	if len(r.flow.team.joins) != 5 || len(r.flow.signIns) != 0 || len(r.flow.team.onTeam) != 0 {
		t.Fatalf("completions: %d joins, %d plain, %d on team", len(r.flow.team.joins), len(r.flow.signIns), len(r.flow.team.onTeam))
	}
	if j := r.flow.team.joins[0]; j.slug != "acme" || j.link != "join-link-value" || j.terms != "2026-11" || j.in.Subject != "subject-1" {
		t.Fatalf("join completion %+v", j)
	}
	for _, key := range []string{"expired", "team_read_only", "join_queue_full", "no_access", "confirm_email", "disabled",
		"account_deleted", "use_password", "unverified", "try_again"} {
		r.flow.key = key
		rec, cookie := r.start(t, "google", joinBody, acmeOrigin)
		code, state := r.authorize(t, rec.Header().Get("Location"))
		wantResult(t, r.serve(googleCallback(code, state, cookie)), "error="+key)
	}
}

// The callback reads the team only from the spent row: a slug in the callback's query changes
// nothing, and a row whose join fields are broken never reaches the completion.
func TestTeamCallbackTrustsOnlyTheRow(t *testing.T) {
	r := newTeamRig(t)
	rec, cookie := r.start(t, "google", "target=signin&team=acme", acmeOrigin)
	code, state := r.authorize(t, rec.Header().Get("Location"))
	req := googleCallback(code, state, cookie)
	q := req.URL.Query()
	q.Set("team", "other")
	q.Set("return", "https://evil.example")
	req.URL.RawQuery = q.Encode()
	cb := r.serve(req)
	wantResult(t, cb, "code="+r.flow.code)
	if got := r.flow.team.onTeam[0].slug; got != "acme" {
		t.Fatalf("completion on %q, want the row's acme", got)
	}
	if loc := cb.Header().Get("Location"); !strings.HasPrefix(loc, resultURL+"#") {
		t.Fatalf("the code went to %q", loc)
	}
	for _, row := range []platformstore.OAuthState{
		{Target: platformstore.OAuthTargetJoinLink, ReturnSlug: "", JoinLink: "join-link-value", TermsVersion: "2026-11"},
		{Target: platformstore.OAuthTargetJoinLink, ReturnSlug: "evil.example", JoinLink: "join-link-value", TermsVersion: "2026-11"},
		{Target: platformstore.OAuthTargetJoinLink, ReturnSlug: "acme", JoinLink: "", TermsVersion: "2026-11"},
		{Target: platformstore.OAuthTargetJoinLink, ReturnSlug: "acme", JoinLink: "join-link-value", TermsVersion: ""},
	} {
		before := len(r.flow.team.joins)
		if _, _, key := r.h.completeJoinLink(context.Background(), row, platformstore.ProviderSignIn{}); key != KeyTryAgain {
			t.Errorf("row %+v: key %q", row, key)
		}
		if len(r.flow.team.joins) != before {
			t.Errorf("row %+v reached the completion", row)
		}
	}
}
