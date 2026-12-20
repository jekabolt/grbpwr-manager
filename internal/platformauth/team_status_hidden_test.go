package platformauth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jekabolt/grbpwr-manager/internal/platformauth/oauthflow"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
)

// A team nobody may enter now (pending, in review, being set up, deleted; tenant.Status.Enterable)
// shows neither its name nor a way in, read cold from its row: its join link and its invite answer
// as dead ones (JoinLinkInfo, GetInvite), and a Google start on its address, its join link or its
// invite answers as an unknown address / a dead token does (the same code, body and no cookie, no
// state row). An active or suspended team shows its name. A team that stops being enterable while
// the person is at Google is not entered: a sign-in on its address is a plain one, a join link and an
// invite are expired, no account and no membership made.
func TestTeamNobodyMayEnterIsHidden(t *testing.T) {
	j := newJoinTeam(t, "hide-st")
	e := newOAuthE2E(t, j.flow, "10.9.6.1")
	const slug, teamOrigin = "hide-st", "https://hide-st.beta.lekalo.studio"
	ctx := ctxFrom("10.9.6.2", "")
	link := j.joinLink()
	const invited = "delivered+hidestinv@resend.dev"
	tok, _ := j.invite(invited, writeProducts)
	const mem = "delivered+hidestmem@resend.dev"
	j.addUser(mem, "hidestmem")
	j.addMember(mem)

	signIn := url.Values{"target": {"signin"}, "team": {slug}}
	joinForm := url.Values{"target": {"join_link"}, "team": {slug}, "link": {link}, "terms_accepted": {"true"}}
	inviteForm := url.Values{"target": {"invite"}, "invite_token": {tok}, "terms_accepted": {"true"}}

	// What a dead link, a dead token and an unknown address answer.
	_, deadLink := j.svc.JoinLinkInfo(ctx, j.teamID, &auth.JoinLinkInfoRequest{Link: "not-the-link"})
	_, deadInvite := j.svc.GetInvite(ctx, &auth.GetInviteRequest{Token: "not-an-invite-token"})
	if deadLink == nil || deadInvite == nil {
		t.Fatal("a dead link or token answered")
	}
	type answer struct {
		code   int
		body   string
		cookie bool
	}
	ans := func(rec *httptest.ResponseRecorder, cookie *http.Cookie) answer {
		return answer{rec.Code, rec.Body.String(), cookie != nil}
	}
	const nobody, nobodyOrigin = "nobody-here", "https://nobody-here.beta.lekalo.studio"
	unknownSignIn := ans(e.start("google", url.Values{"target": {"signin"}, "team": {nobody}}, nobodyOrigin))
	unknownJoin := ans(e.start("google", url.Values{"target": {"join_link"}, "team": {nobody}, "link": {link},
		"terms_accepted": {"true"}}, nobodyOrigin))
	deadInviteStart := ans(e.start("google", url.Values{"target": {"invite"}, "invite_token": {"not-an-invite-token"},
		"terms_accepted": {"true"}}, teamOrigin))
	if unknownSignIn.cookie || unknownJoin.cookie || deadInviteStart.cookie {
		t.Fatal("a refused start set a cookie")
	}
	states := func() int { return j.count(`SELECT COUNT(*) FROM oauth_state`) }
	statesBefore := states()

	for _, st := range []string{"pending", "review", "provisioning", "deleted"} {
		j.setStatus(st) // the directory told: the reads below are cold
		if _, err := j.svc.JoinLinkInfo(ctx, j.teamID, &auth.JoinLinkInfoRequest{Link: link}); err == nil || err.Error() != deadLink.Error() {
			t.Errorf("%s: join link info %v, a dead link %v", st, err, deadLink)
		}
		if got, err := j.svc.GetInvite(ctx, &auth.GetInviteRequest{Token: tok}); err == nil || err.Error() != deadInvite.Error() {
			t.Errorf("%s: invite %q %v, a dead token %v", st, got.GetTeamName(), err, deadInvite)
		}
		for _, c := range []struct {
			what string
			form url.Values
			want answer
		}{
			{"sign-in on the address", signIn, unknownSignIn},
			{"join link", joinForm, unknownJoin},
			{"invite", inviteForm, deadInviteStart},
		} {
			if got := ans(e.start("google", c.form, teamOrigin)); got != c.want {
				t.Errorf("%s: %s start answered %+v, want %+v", st, c.what, got, c.want)
			}
		}
	}
	if n := states(); n != statesBefore {
		t.Errorf("refused starts left %d state rows", n-statesBefore)
	}

	for _, st := range []string{"active", "suspended"} {
		j.setStatus(st)
		if got, err := j.svc.JoinLinkInfo(ctx, j.teamID, &auth.JoinLinkInfoRequest{Link: link}); err != nil || got.GetTeamName() != slug {
			t.Errorf("%s: join link info %q %v", st, got.GetTeamName(), err)
		}
		if got, err := j.svc.GetInvite(ctx, &auth.GetInviteRequest{Token: tok}); err != nil || got.GetTeamName() != slug {
			t.Errorf("%s: invite %q %v", st, got.GetTeamName(), err)
		}
	}
	j.setStatus("active")

	// Gone from enterable while the person is at Google.
	users := func(email string) int { return j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ?`, email) }
	for _, st := range []string{"review", "provisioning"} {
		e.idp.SetClaims(googleID("g-hidest-mem", mem, "resend.dev"))
		code, _, key := e.runTeam(signIn, teamOrigin, func() { j.setStatus(st) })
		if key != "" {
			t.Fatalf("%s mid sign-in: %q", st, key)
		}
		if ex := e.exchange(code); ex.GetEnterTeamSlug() != "" {
			t.Errorf("%s mid sign-in: enters %q", st, ex.GetEnterTeamSlug())
		}
		j.setStatus("active")

		late := "delivered+hidestjoin-" + st + "@resend.dev"
		e.idp.SetClaims(googleID("g-hidest-join-"+st, late, "resend.dev"))
		if _, _, key := e.runTeam(joinForm, teamOrigin, func() { j.setStatus(st) }); key != oauthflow.KeyExpired {
			t.Errorf("%s mid join link: %q", st, key)
		}
		if users(late) != 0 {
			t.Errorf("%s mid join link: an account was made", st)
		}
		j.setStatus("active")

		e.idp.SetClaims(googleID("g-hidest-inv", invited, "resend.dev"))
		if _, _, key := e.runTeam(inviteForm, teamOrigin, func() { j.setStatus(st) }); key != oauthflow.KeyExpired {
			t.Errorf("%s mid invite: %q", st, key)
		}
		if users(invited) != 0 || j.count(`SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = ? AND u.email = ?`, j.teamID, invited) != 0 {
			t.Errorf("%s mid invite: an account or a membership was made", st)
		}
		j.setStatus("active")
	}
}
