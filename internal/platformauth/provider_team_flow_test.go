package platformauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauthflow"
	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
	"google.golang.org/grpc/codes"
)

// Provider sign-in on a team's address and on a team's join link, end to end (accounts-flow S4):
// the real start and callback handlers, the fake IdP, this package's Service on the test MySQL.

// teamOutcome reads the 303 to the result page: the code (with its join state) or the refusal.
func teamOutcome(t *testing.T, rec *httptest.ResponseRecorder) (code, join, key string) {
	t.Helper()
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, oauthResultPage) {
		t.Fatalf("answered %d, to the result page: %t", rec.Code, strings.HasPrefix(loc, oauthResultPage))
	}
	frag, err := url.ParseQuery(strings.TrimPrefix(loc, oauthResultPage))
	if err != nil || (frag.Get("code") == "") == (frag.Get("error") == "") {
		t.Fatal("the result fragment is not one code= or error=")
	}
	if frag.Get("error") != "" && len(frag) != 1 {
		t.Fatal("a refusal carries more than its key")
	}
	return frag.Get("code"), frag.Get("join"), frag.Get("error")
}

// runTeam is one round from origin; the callback is handed to the caller only after between runs
// (a rotation, a suspension between leaving for the provider and coming back).
func (e *oauthE2E) runTeam(form url.Values, origin string, between func()) (code, join, key string) {
	e.t.Helper()
	rec, cookie := e.start("google", form, origin)
	if rec.Code != http.StatusSeeOther || cookie == nil {
		e.t.Fatalf("start answered %d (cookie set: %t): %s", rec.Code, cookie != nil, rec.Body.String())
	}
	c, s := e.authorize(rec.Header().Get("Location"))
	if between != nil {
		between()
	}
	return teamOutcome(e.t, e.callback("google", c, s, cookie, nil))
}

func (j *joinTeam) addUser(email, handle string) {
	j.t.Helper()
	if _, err := j.st.DB().Exec(`INSERT INTO platform_user (email, handle, password_hash, status, email_verified_at)
VALUES (?, ?, 'x', 'active', UTC_TIMESTAMP(3))`, email, handle); err != nil {
		j.t.Fatal(err)
	}
}

func (j *joinTeam) addMember(email string) {
	j.t.Helper()
	if _, err := j.st.DB().Exec(`INSERT INTO team_member (team_id, user_id, role, status)
SELECT ?, id, 'member', 'active' FROM platform_user WHERE email = ?`, j.teamID, email); err != nil {
		j.t.Fatal(err)
	}
	var handle string
	if err := j.st.DB().Get(&handle, `SELECT handle FROM platform_user WHERE email = ?`, email); err != nil {
		j.t.Fatal(err)
	}
	j.setAccount(handle, true, false) // the team's base has the account, enabled
}

// setAccount puts the account into the team's base (or takes it out), enabled or disabled there.
func (j *joinTeam) setAccount(handle string, there, disabled bool) {
	j.teams.mu.Lock()
	defer j.teams.mu.Unlock()
	if !there {
		delete(j.teams.ensured, handle)
		return
	}
	j.teams.ensured[handle] = []entity.AdminPermission{}
	j.teams.disabled[handle], j.teams.pending[handle] = disabled, false
}

func (j *joinTeam) setStatus(st string) {
	j.t.Helper()
	if _, err := j.st.DB().Exec(`UPDATE team SET status = ? WHERE id = ?`, st, j.teamID); err != nil {
		j.t.Fatal(err)
	}
	j.st.Directory().Invalidate(j.teamID)
}

func (j *joinTeam) joinLink() string {
	j.t.Helper()
	link, err := j.st.SetJoinLinkEnabled(context.Background(), platformstore.JoinLinkChange{
		TeamID: j.teamID, Actor: platformstore.Actor{UserID: j.ownerID}, IP: "10.6.0.1", Now: time.Now(),
	}, true)
	if err != nil {
		j.t.Fatal(err)
	}
	return platformstore.JoinLinkToken(j.svc.pepper, link.TeamID, link.Gen, link.Nonce)
}

func (j *joinTeam) rotateLink() string {
	j.t.Helper()
	link, err := j.st.RotateJoinLink(context.Background(), platformstore.JoinLinkChange{
		TeamID: j.teamID, Actor: platformstore.Actor{UserID: j.ownerID}, IP: "10.6.0.1", Now: time.Now(),
	})
	if err != nil {
		j.t.Fatal(err)
	}
	return platformstore.JoinLinkToken(j.svc.pepper, link.TeamID, link.Gen, link.Nonce)
}

// Sign-in on a team's address: a live member enters it (and a suspended team's member too, read-
// only, as a password sign-in does); a non-member and a removed member get a plain sign-in on the
// site; a provider never makes a membership. Another team's address, the root and a team that is
// not there are refused at the start.
func TestOAuthTeamSignIn(t *testing.T) {
	j := newJoinTeam(t, "oauth-tsi")
	e := newOAuthE2E(t, j.flow, "10.9.2.1")
	const slug, teamOrigin = "oauth-tsi", "https://oauth-tsi.beta.lekalo.studio"
	const mem, stranger = "delivered+s4mem@resend.dev", "delivered+s4stranger@resend.dev"
	j.addUser(mem, "s4mem")
	j.addMember(mem)
	form := url.Values{"target": {"signin"}, "team": {slug}}
	members := func() int { return j.count(`SELECT COUNT(*) FROM team_member WHERE team_id = ?`, j.teamID) }
	before := members()

	for _, bad := range []struct{ what, origin, team string }{
		{"the root host", oauthRootOrigin, slug},
		{"another team's host", "https://other.beta.lekalo.studio", slug},
		{"a team that is not there", "https://nobody-here.beta.lekalo.studio", "nobody-here"},
	} {
		f := url.Values{"target": {"signin"}, "team": {bad.team}}
		if rec, cookie := e.start("google", f, bad.origin); rec.Code != http.StatusForbidden || cookie != nil {
			t.Errorf("team sign-in from %s: %d", bad.what, rec.Code)
		}
	}

	// A live member: the code enters the team; the exchange says the address.
	e.idp.SetClaims(googleID("g-s4-mem", mem, "resend.dev"))
	code, join, key := e.runTeam(form, teamOrigin, nil)
	if key != "" || join != "" {
		t.Fatalf("member: key %q, join %q", key, join)
	}
	ex := e.exchange(code)
	if ex.GetEnterTeamSlug() != slug || ex.GetEmail() != mem {
		t.Fatalf("member: enter %q, email right: %t", ex.GetEnterTeamSlug(), ex.GetEmail() == mem)
	}

	// Not a member: a plain sign-in, a new account with no team.
	e.idp.SetClaims(googleID("g-s4-stranger", stranger, "resend.dev"))
	code, _, key = e.runTeam(form, teamOrigin, nil)
	if key != "" {
		t.Fatalf("stranger: %q", key)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != "" || len(ex.GetTeams()) != 0 {
		t.Fatalf("stranger: enter %q, %d teams", ex.GetEnterTeamSlug(), len(ex.GetTeams()))
	}
	if members() != before {
		t.Fatal("a provider sign-in on a team's address made a membership")
	}

	// Suspended: the member still enters it, read-only (the hand-off and the team say so).
	j.setStatus("suspended")
	e.idp.SetClaims(googleID("g-s4-mem", mem, "resend.dev"))
	code, _, key = e.runTeam(form, teamOrigin, nil)
	if key != "" {
		t.Fatalf("suspended member: %q", key)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != slug {
		t.Fatalf("suspended member: enter %q", ex.GetEnterTeamSlug())
	}
	j.setStatus("active")

	// Disabled in the team's base, or not there at all: the membership row alone does not let the
	// person in, so the code names no team (the hand-off would turn them away).
	for _, c := range []struct {
		what            string
		there, disabled bool
	}{{"disabled in the team", true, true}, {"no account in the team", false, false}} {
		j.setAccount("s4mem", c.there, c.disabled)
		code, _, key = e.runTeam(form, teamOrigin, nil)
		if key != "" {
			t.Fatalf("%s: %q", c.what, key)
		}
		if ex := e.exchange(code); ex.GetEnterTeamSlug() != "" {
			t.Fatalf("%s: enter %q", c.what, ex.GetEnterTeamSlug())
		}
	}
	j.setAccount("s4mem", true, false)

	// A team nobody may enter (the hand-off's own set: active and suspended only) is not started
	// on: the same 403, the same body, no state and no cookie as an address that is not there.
	unknown, _ := e.start("google", url.Values{"target": {"signin"}, "team": {"nobody-here"}},
		"https://nobody-here.beta.lekalo.studio")
	asUnknown := func(what string) {
		t.Helper()
		rec, cookie := e.start("google", form, teamOrigin)
		if rec.Code != unknown.Code || rec.Body.String() != unknown.Body.String() || cookie != nil ||
			rec.Header().Get("Content-Type") != unknown.Header().Get("Content-Type") ||
			rec.Header().Get("Location") != "" || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: start answered %d %q (cookie set: %t), an unknown address %d %q",
				what, rec.Code, rec.Body.String(), cookie != nil, unknown.Code, unknown.Body.String())
		}
	}
	if unknown.Code != http.StatusForbidden {
		t.Fatalf("unknown address: %d", unknown.Code)
	}
	states := func() int { return j.count(`SELECT COUNT(*) FROM oauth_state`) }
	statesBefore := states()
	for _, st := range []string{"pending", "review", "provisioning"} {
		j.setStatus(st)
		asUnknown("team in " + st)
	}
	j.setStatus("active")
	// Deleted a moment ago, the directory's copy still warm: refused from the row, not the cache —
	// and the cache is left as it was (a request with no sign-in drops no team's entry).
	ctx := context.Background()
	if rec, _ := e.start("google", form, teamOrigin); rec.Code != http.StatusSeeOther {
		t.Fatalf("active team: start %d", rec.Code)
	}
	statesBefore++
	if tm, err := j.st.Directory().BySlug(ctx, slug); err != nil || tm.Status != tenant.StatusActive {
		t.Fatalf("warm the directory: %v %v", tm.Status, err)
	}
	if _, err := j.st.DB().Exec(`UPDATE team SET status = 'deleted' WHERE id = ?`, j.teamID); err != nil {
		t.Fatal(err)
	}
	asUnknown("team just deleted")
	if tm, err := j.st.Directory().BySlug(ctx, slug); err != nil || tm.Status != tenant.StatusActive {
		t.Errorf("the start touched the directory's warm copy: %v %v", tm.Status, err)
	}
	// A refused start writes nothing into the cache either: a team refused while pending and made
	// active behind the cache's back reads as active, not as the pending copy a start left.
	j.setStatus("pending")
	asUnknown("team pending, cache cold")
	if _, err := j.st.DB().Exec(`UPDATE team SET status = 'active' WHERE id = ?`, j.teamID); err != nil {
		t.Fatal(err)
	}
	if tm, err := j.st.Directory().BySlug(ctx, slug); err != nil || tm.Status != tenant.StatusActive {
		t.Errorf("the refused start cached the team: %v %v", tm.Status, err)
	}
	// A retired address inside its redirect window answers as the card does: not found.
	const retired = "oauth-tsi-old"
	if _, err := j.st.DB().Exec(`INSERT INTO team_slug_history (slug, team_id, retired_at, redirect_until)
VALUES (?, ?, UTC_TIMESTAMP(3), UTC_TIMESTAMP(3) + INTERVAL 30 DAY)`, retired, j.teamID); err != nil {
		t.Fatal(err)
	}
	if tm, err := j.st.Directory().BySlug(ctx, retired); err != nil || tm.ID != j.teamID {
		t.Fatalf("the retired address no longer redirects in the directory: %v", err)
	}
	if rec, cookie := e.start("google", url.Values{"target": {"signin"}, "team": {retired}},
		"https://"+retired+".beta.lekalo.studio"); rec.Code != unknown.Code || rec.Body.String() != unknown.Body.String() || cookie != nil {
		t.Errorf("retired address: start answered %d %q, an unknown address %d", rec.Code, rec.Body.String(), unknown.Code)
	}
	if n := states(); n != statesBefore {
		t.Errorf("refused starts left %d state rows", n-statesBefore)
	}
	j.setStatus("active")

	// Removed: a plain sign-in.
	j.remove(mem)
	code, _, key = e.runTeam(form, teamOrigin, nil)
	if key != "" {
		t.Fatalf("removed member: %q", key)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != "" {
		t.Fatalf("removed member enters %q", ex.GetEnterTeamSlug())
	}

	// The team gone between the start and the return: a plain sign-in, nothing entered.
	if _, err := j.st.DB().Exec(`UPDATE team_member SET status = 'active' WHERE team_id = ?`, j.teamID); err != nil {
		t.Fatal(err)
	}
	code, _, key = e.runTeam(form, teamOrigin, func() { j.setStatus("deleted") })
	if key != "" {
		t.Fatalf("team deleted mid-flow: %q", key)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != "" {
		t.Fatalf("deleted team entered: %q", ex.GetEnterTeamSlug())
	}
}

// A team's address answers one rule for its card and for a provider start (enterableAtAddress):
// for every status the column holds, the card, the start's read and the hand-off's
// tenant.Status.Enterable agree; a retired address answers neither.
func TestEnterableAtAddressIsTheHandoffSet(t *testing.T) {
	j := newJoinTeam(t, "addr-rule")
	ctx := context.Background()
	for _, st := range []tenant.Status{tenant.StatusPending, tenant.StatusReview, tenant.StatusProvisioning,
		tenant.StatusActive, tenant.StatusSuspended, tenant.StatusDeleted} {
		if _, err := j.st.DB().Exec(`UPDATE team SET status = ? WHERE id = ?`, string(st), j.teamID); err != nil {
			t.Fatal(err)
		}
		_, card, err := j.st.TeamCardBySlug(ctx, "addr-rule")
		if err != nil {
			t.Fatal(err)
		}
		team, start, err := j.st.EnterableTeamBySlug(ctx, "addr-rule")
		if err != nil {
			t.Fatal(err)
		}
		if card != st.Enterable() || start != st.Enterable() {
			t.Errorf("%s: card %t, start %t, hand-off %t", st, card, start, st.Enterable())
		}
		if start && (team.ID != j.teamID || team.Status != st || team.Slug != "addr-rule") {
			t.Errorf("%s: start read %+v", st, team)
		}
		_, err = j.svc.OAuthTeam(ctx, "addr-rule")
		if st.Enterable() != (err == nil) || (err != nil && !errors.Is(err, tenant.ErrNotFound)) {
			t.Errorf("%s: OAuthTeam %v", st, err)
		}
	}
	j.setStatus("active")
	if _, err := j.st.DB().Exec(`INSERT INTO team_slug_history (slug, team_id, retired_at, redirect_until)
VALUES ('addr-rule-old', ?, UTC_TIMESTAMP(3), UTC_TIMESTAMP(3) + INTERVAL 30 DAY)`, j.teamID); err != nil {
		t.Fatal(err)
	}
	_, card, err1 := j.st.TeamCardBySlug(ctx, "addr-rule-old")
	_, start, err2 := j.st.EnterableTeamBySlug(ctx, "addr-rule-old")
	if card || start || err1 != nil || err2 != nil {
		t.Errorf("retired address: card %t, start %t (%v %v)", card, start, err1, err2)
	}
}

// Google on a join link: the link and the terms first; a new account (terms stored) asks to join;
// an existing account the same; an open invite joins at once; a member is already_member; a
// repeated return makes no second request; a link rotated or a team suspended between the start and
// the return refuses with nothing made; another team's host or a link of another team is refused.
func TestOAuthJoinLink(t *testing.T) {
	j := newJoinTeam(t, "oauth-jl")
	e := newOAuthE2E(t, j.flow, "10.9.3.1")
	const slug, teamOrigin = "oauth-jl", "https://oauth-jl.beta.lekalo.studio"
	link := j.joinLink()
	form := func(l string) url.Values {
		return url.Values{"target": {"join_link"}, "team": {slug}, "link": {l}, "terms_accepted": {"true"}}
	}
	requests := func(email string) int {
		return j.count(`SELECT COUNT(*) FROM team_join_request r JOIN platform_user u ON u.id = r.user_id
WHERE r.team_id = ? AND u.email = ?`, j.teamID, email)
	}
	users := func(email string) int { return j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ?`, email) }

	// The start's refusals: no terms, a dead link, another team's host, the root.
	noTerms := form(link)
	noTerms.Del("terms_accepted")
	if rec, cookie := e.start("google", noTerms, teamOrigin); rec.Code != http.StatusBadRequest || cookie != nil ||
		!strings.Contains(rec.Body.String(), "terms_required") {
		t.Fatalf("join link without the terms: %d", rec.Code)
	}
	if rec, cookie := e.start("google", form("not-the-link"), teamOrigin); cookie != nil {
		t.Fatal("a dead link started a flow")
	} else if _, _, key := teamOutcome(t, rec); key != oauthflow.KeyExpired {
		t.Fatalf("dead link at the start: %q", key)
	}
	for _, o := range []string{oauthRootOrigin, "https://other.beta.lekalo.studio"} {
		if rec, cookie := e.start("google", form(link), o); rec.Code != http.StatusForbidden || cookie != nil {
			t.Errorf("join link from %s: %d", o, rec.Code)
		}
	}

	// A new account: made with the terms, asks to join; the exchange gives the address, no team.
	const fresh = "delivered+s4fresh@resend.dev"
	e.idp.SetClaims(googleID("g-s4-fresh", fresh, "resend.dev"))
	code, join, key := e.runTeam(form(link), teamOrigin, nil)
	if key != "" || join != string(platformstore.JoinPending) {
		t.Fatalf("new account: key %q, join %q", key, join)
	}
	if ex := e.exchange(code); ex.GetEmail() != fresh || ex.GetEnterTeamSlug() != "" {
		t.Fatalf("new account: email right %t, enter %q", ex.GetEmail() == fresh, ex.GetEnterTeamSlug())
	}
	if n := j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ? AND terms_version = ?`, fresh, DefaultTermsVersion); n != 1 {
		t.Fatal("the new account has no accepted terms")
	}
	if requests(fresh) != 1 {
		t.Fatalf("new account: %d requests", requests(fresh))
	}

	// The same person comes back again: still pending, still one request.
	_, join, key = e.runTeam(form(link), teamOrigin, nil)
	if key != "" || join != string(platformstore.JoinPending) || requests(fresh) != 1 {
		t.Fatalf("repeated return: key %q, join %q, %d requests", key, join, requests(fresh))
	}

	// An existing account (by its verified address): asks to join, no second account.
	const old = "delivered+s4old@resend.dev"
	j.addUser(old, "s4old")
	e.idp.SetClaims(googleID("g-s4-old", old, "resend.dev"))
	if _, join, key := e.runTeam(form(link), teamOrigin, nil); key != "" || join != string(platformstore.JoinPending) {
		t.Fatalf("existing account: key %q, join %q", key, join)
	}
	if users(old) != 1 || requests(old) != 1 {
		t.Fatalf("existing account: %d accounts, %d requests", users(old), requests(old))
	}

	// An open invite for the address: joined at once, and the code enters the team.
	const invited = "delivered+s4inv@resend.dev"
	j.invite(invited, writeProducts)
	e.idp.SetClaims(googleID("g-s4-inv", invited, "resend.dev"))
	code, join, key = e.runTeam(form(link), teamOrigin, nil)
	if key != "" || join != string(platformstore.JoinJoined) {
		t.Fatalf("invited: key %q, join %q", key, join)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != slug {
		t.Fatalf("invited: enter %q", ex.GetEnterTeamSlug())
	}
	if st := j.membership(invited); st != "active" {
		t.Fatalf("invited: membership %s", st)
	}

	// A member: already_member, enters.
	code, join, key = e.runTeam(form(link), teamOrigin, nil)
	if key != "" || join != string(platformstore.JoinAlreadyMember) {
		t.Fatalf("member: key %q, join %q", key, join)
	}
	if ex := e.exchange(code); ex.GetEnterTeamSlug() != slug {
		t.Fatalf("member: enter %q", ex.GetEnterTeamSlug())
	}

	// The link rotated while the person was at the provider: expired, no account made.
	const late = "delivered+s4late@resend.dev"
	e.idp.SetClaims(googleID("g-s4-late", late, "resend.dev"))
	var fresh2 string
	if _, _, key := e.runTeam(form(link), teamOrigin, func() { fresh2 = j.rotateLink() }); key != oauthflow.KeyExpired {
		t.Fatalf("rotated mid-flow: %q", key)
	}
	if users(late) != 0 {
		t.Fatal("a rotated link made an account")
	}
	// The old link at the start now: expired too.
	if rec, cookie := e.start("google", form(link), teamOrigin); cookie != nil {
		t.Fatal("the rotated link started a flow")
	} else if _, _, key := teamOutcome(t, rec); key != oauthflow.KeyExpired {
		t.Fatalf("rotated link at the start: %q", key)
	}

	// Suspended while at the provider: read-only, no account made, no request.
	if _, _, key := e.runTeam(form(fresh2), teamOrigin, func() { j.setStatus("suspended") }); key != oauthflow.KeyTeamReadOnly {
		t.Fatalf("suspended mid-flow: %q", key)
	}
	if users(late) != 0 {
		t.Fatal("a suspended team's link made an account")
	}
	j.setStatus("active")

	// The link switched off while the person was at the provider: expired, no account made, no
	// request; after that it is refused at the start, and turning it on again gives a new link
	// (the old one stays dead).
	if _, _, key := e.runTeam(form(fresh2), teamOrigin, func() { j.setLink(false) }); key != oauthflow.KeyExpired {
		t.Fatalf("switched off mid-flow: %q", key)
	}
	if users(late) != 0 || requests(late) != 0 {
		t.Fatalf("a switched-off link: %d accounts, %d requests", users(late), requests(late))
	}
	if rec, cookie := e.start("google", form(fresh2), teamOrigin); cookie != nil {
		t.Fatal("a switched-off link started a flow")
	} else if _, _, key := teamOutcome(t, rec); key != oauthflow.KeyExpired {
		t.Fatalf("switched-off link at the start: %q", key)
	}
	j.setLink(true)
	if rec, cookie := e.start("google", form(fresh2), teamOrigin); cookie != nil {
		t.Fatal("the link before the switch-off started a flow after it came back")
	} else if _, _, key := teamOutcome(t, rec); key != oauthflow.KeyExpired {
		t.Fatalf("old link after on again: %q", key)
	}

	// Another team's link (the same generation and nonce, signed for another team) on this team's
	// address: refused at the start.
	var cur platformstore.TeamJoinLink
	if err := j.st.DB().Get(&cur, `SELECT team_id, gen, nonce FROM team_join_link WHERE team_id = ?`, j.teamID); err != nil {
		t.Fatal(err)
	}
	foreign := platformstore.JoinLinkToken(j.svc.pepper, j.teamID+1000, cur.Gen, cur.Nonce)
	if rec, cookie := e.start("google", form(foreign), teamOrigin); cookie != nil {
		t.Fatal("another team's link started a flow")
	} else if _, _, key := teamOutcome(t, rec); key != oauthflow.KeyExpired {
		t.Fatalf("another team's link: %q", key)
	}
}

// The race the pre-check cannot see (PR #174 review): the link rotated, or the team suspended,
// after the account and its code were made and before the join. The callback refuses, nothing
// joins, no request is made, and the code is spent: no live code is left. The account stays, as
// after a Google sign-in on the site.
func TestOAuthJoinLinkRaceBurnsCode(t *testing.T) {
	j := newJoinTeam(t, "oauth-jr")
	e := newOAuthE2E(t, j.flow, "10.9.5.1")
	const slug, teamOrigin = "oauth-jr", "https://oauth-jr.beta.lekalo.studio"
	form := func(l string) url.Values {
		return url.Values{"target": {"join_link"}, "team": {slug}, "link": {l}, "terms_accepted": {"true"}}
	}
	t.Cleanup(func() { j.svc.testHooks.joinAccountMade = nil })
	link := j.joinLink()
	for i, c := range []struct {
		what  string
		race  func()
		want  string
		after func()
	}{
		{"link rotated", func() { link = j.rotateLink() }, oauthflow.KeyExpired, nil},
		{"team suspended", func() { j.setStatus("suspended") }, oauthflow.KeyTeamReadOnly, func() { j.setStatus("active") }},
	} {
		email := fmt.Sprintf("delivered+s4race%d@resend.dev", i)
		e.idp.SetClaims(googleID(fmt.Sprintf("g-s4-race-%d", i), email, "resend.dev"))
		raced := 0
		j.svc.testHooks.joinAccountMade = func() { raced++; c.race() }
		code, join, key := e.runTeam(form(link), teamOrigin, nil)
		j.svc.testHooks.joinAccountMade = nil
		if raced != 1 || key != c.want || code != "" || join != "" {
			t.Fatalf("%s: raced %d, key %q, code given %t, join %q", c.what, raced, key, code != "", join)
		}
		uid := j.count(`SELECT COALESCE(MAX(id), 0) FROM platform_user WHERE email = ?`, email)
		if uid == 0 {
			t.Fatalf("%s: the account was not made, the race was not reached", c.what)
		}
		if n := j.count(`SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'signin'`, uid); n != 1 {
			t.Fatalf("%s: %d sign-in codes, want the one made", c.what, n)
		}
		if n := j.count(`SELECT COUNT(*) FROM email_token WHERE user_id = ? AND purpose = 'signin' AND used_at IS NULL`, uid); n != 0 {
			t.Fatalf("%s: a live sign-in code is left", c.what)
		}
		if n := j.count(`SELECT COUNT(*) FROM team_member WHERE team_id = ? AND user_id = ?`, j.teamID, uid); n != 0 {
			t.Fatalf("%s: a membership was made", c.what)
		}
		if n := j.count(`SELECT COUNT(*) FROM team_join_request WHERE team_id = ? AND user_id = ?`, j.teamID, uid); n != 0 {
			t.Fatalf("%s: a join request was made", c.what)
		}
		if c.after != nil {
			c.after()
		}
	}
}

// The callback's join-link refusals for an account that may not join: an operator is sent to the
// password before anything; a disabled account is refused as at a password sign-in.
func TestOAuthJoinLinkRefusedAccounts(t *testing.T) {
	j := newJoinTeam(t, "oauth-jlr")
	e := newOAuthE2E(t, j.flow, "10.9.4.1")
	const slug, teamOrigin = "oauth-jlr", "https://oauth-jlr.beta.lekalo.studio"
	link := j.joinLink()
	form := url.Values{"target": {"join_link"}, "team": {slug}, "link": {link}, "terms_accepted": {"true"}}

	if _, err := j.st.DB().Exec(`INSERT INTO platform_user (email, handle, password_hash, status, is_operator, email_verified_at)
VALUES ('delivered+b3op@resend.dev', 's4op', 'x', 'active', 1, UTC_TIMESTAMP(3))`); err != nil {
		t.Fatal(err)
	}
	e.idp.SetClaims(googleID("g-s4-op", "delivered+b3op@resend.dev", "resend.dev"))
	if _, _, key := e.runTeam(form, teamOrigin, nil); key != oauthflow.KeyUsePassword {
		t.Fatalf("operator: %q", key)
	}
	const dis = "delivered+s4dis@resend.dev"
	if _, err := j.st.DB().Exec(`INSERT INTO platform_user (email, handle, password_hash, status, email_verified_at)
VALUES (?, 's4dis', 'x', 'disabled', UTC_TIMESTAMP(3))`, dis); err != nil {
		t.Fatal(err)
	}
	e.idp.SetClaims(googleID("g-s4-dis", dis, "resend.dev"))
	if _, _, key := e.runTeam(form, teamOrigin, nil); key != oauthflow.KeyDisabled {
		t.Fatalf("disabled: %q", key)
	}
	// A password an owner of another team set (accounts-flow S2): Google proves the inbox and
	// leaves the mark; the join is refused with its own key and its code burned.
	const marked = "delivered+s4mark@resend.dev"
	if _, err := j.st.DB().Exec(`INSERT INTO platform_user (email, handle, password_hash, status, email_verified_at,
password_set_team, password_set_at) VALUES (?, 's4mark', 'x', 'active', UTC_TIMESTAMP(3), ?, UTC_TIMESTAMP(3))`,
		marked, j.teamID+1000); err != nil {
		t.Fatal(err)
	}
	e.idp.SetClaims(googleID("g-s4-mark", marked, "resend.dev"))
	if code, _, key := e.runTeam(form, teamOrigin, nil); key != oauthflow.KeyResetPasswordFirst || code != "" {
		t.Fatalf("marked: %q", key)
	}
	if j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ? AND password_set_team IS NOT NULL`, marked) != 1 {
		t.Fatal("the Google sign-in took the mark off")
	}
	// Not vouched for by the provider: nothing made, nothing asked.
	const unv = "delivered+s4unv@resend.dev"
	c := googleID("g-s4-unv", unv, "")
	c.EmailVerified = false
	e.idp.SetClaims(c)
	if _, _, key := e.runTeam(form, teamOrigin, nil); key != oauthflow.KeyUnverified {
		t.Fatalf("unverified: %q", key)
	}
	if j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ?`, unv) != 0 ||
		j.count(`SELECT COUNT(*) FROM team_join_request WHERE team_id = ?`, j.teamID) != 0 {
		t.Fatal("a refused account was made or asked to join")
	}
}

// The public card: a team's name and its logo; no logo is an empty url; no such address, a deleted
// team, one pending or awaiting review answer the one not_found; a suspended team answers as live.
func TestGetTeamCard(t *testing.T) {
	j := newJoinTeam(t, "card-team")
	ctx := ctxFrom("10.9.5.1", "")
	card := func(slug string) (*auth.GetTeamCardResponse, error) {
		return j.svc.GetTeamCard(ctx, &auth.GetTeamCardRequest{Slug: slug})
	}
	got, err := card("card-team")
	if err != nil || got.GetName() != "card-team" || got.GetLogoUrl() != "" {
		t.Fatalf("no logo: %+v %v", got, err)
	}
	sha := strings.Repeat("ab", 32)
	if _, err := j.st.DB().Exec(`INSERT INTO team_logo (team_id, png, sha256) VALUES (?, ?, ?)`, j.teamID, []byte{0x89, 'P', 'N', 'G'}, sha); err != nil {
		t.Fatal(err)
	}
	got, err = card(" Card-Team ")
	if err != nil || got.GetLogoUrl() != j.svc.LogoURL("card-team", sha) || got.GetLogoUrl() == "" {
		t.Fatalf("logo: %+v %v", got, err)
	}
	j.setStatus("suspended")
	if got, err := card("card-team"); err != nil || got.GetLogoUrl() == "" {
		t.Fatalf("suspended: %+v %v", got, err)
	}
	// A status change the directory cache has not heard of yet (another instance made it): the card
	// answers the team as it is now, not as the cache last saw it.
	j.setStatus("active")
	if _, err := j.st.Directory().BySlug(ctx, "card-team"); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"deleted", "review", "active"} {
		if _, err := j.st.DB().Exec(`UPDATE team SET status = ? WHERE id = ?`, st, j.teamID); err != nil {
			t.Fatal(err)
		}
		_, err := card("card-team")
		if st == "active" {
			if err != nil {
				t.Fatalf("active again, cache not told: %v", err)
			}
			continue
		}
		wantCode(t, err, codes.NotFound, "card of a "+st+" team the cache still holds as active")
	}
	for _, st := range []string{"pending", "review", "provisioning", "deleted"} {
		j.setStatus(st)
		_, err := card("card-team")
		wantCode(t, err, codes.NotFound, "card of a "+st+" team")
		if err.Error() != errNoTeamCard().Error() {
			t.Errorf("%s team: %v, want the one not_found", st, err)
		}
	}
	for _, slug := range []string{"no-such-team", "", "-bad", strings.Repeat("a", 64), "a.b"} {
		_, err := card(slug)
		wantCode(t, err, codes.NotFound, "card of "+slug)
		if err.Error() != errNoTeamCard().Error() {
			t.Errorf("%q: %v, want the one not_found", slug, err)
		}
	}
}
