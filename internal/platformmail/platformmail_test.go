package platformmail

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/jekabolt/grbpwr-manager/internal/mail"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
)

func TestWorkspaceAddressStyles(t *testing.T) {
	original := platformurl.WorkspaceStyle
	t.Cleanup(func() { platformurl.WorkspaceStyle = original })
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	p := Payload{TeamName: "Atelier", Link: "https://beta.lekalo.studio/", Slug: "atelier"}

	platformurl.WorkspaceStyle = platformurl.SubdomainStyle
	oldStyle, err := tpl.render(KindTeamApproved, p, "beta.lekalo.studio")
	if err != nil || !strings.Contains(oldStyle.Text, "atelier.beta.lekalo.studio") {
		t.Fatalf("subdomain address: %q, %v", oldStyle.Text, err)
	}
	platformurl.WorkspaceStyle = platformurl.PathStyle
	pathStyle, err := tpl.render(KindTeamApproved, p, "beta.lekalo.studio")
	if err != nil || !strings.Contains(pathStyle.Text, "beta.lekalo.studio/atelier") {
		t.Fatalf("path address: %q, %v", pathStyle.Text, err)
	}
}

func TestRenderLetters(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	until := time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC)
	deleted := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		kind    string
		p       Payload
		subject string
		want    []string
	}{
		{KindVerify, Payload{Code: "482913", Slug: "atelier"},
			"482 913 · CONFIRM EMAIL", []string{"482 913", "ENTER THIS CODE TO COMPLETE YOUR REGISTRATION.", "VALID FOR 24 HOURS"}},
		{KindReset, Payload{Code: "731054", Link: "https://beta.lekalo.studio/reset#token=def"},
			"731 054 · RESET PASSWORD", []string{"731 054", "reset#token=def"}},
		{KindInvite, Payload{TeamName: "Atelier & Co", From: "anna", Link: "https://beta.lekalo.studio/join#token=ghi"},
			"INVITATION TO JOIN ATELIER & CO ON LEKALO STUDIO", []string{"join#token=ghi", "INVITED BY ANNA", "JOIN ATELIER & CO"}},
		{KindJoinCode, Payload{Code: "182736", TeamName: "Atelier Anna", Slug: "atelier-anna"},
			"182 736 · CONFIRM EMAIL", []string{"182 736", "ENTER THIS CODE TO JOIN ATELIER ANNA.", "VALID FOR 24 HOURS"}},
		{KindJoinRequest, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Email: "joiner@example.com", Link: "https://atelier-anna.beta.lekalo.studio/workspace#people"},
			"JOIN REQUEST · ATELIER ANNA", []string{"ATELIER ANNA", "joiner@example.com", "REVIEW REQUESTS"}},
		{KindJoinApproved, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Link: "https://atelier-anna.beta.lekalo.studio/"},
			"ATELIER ANNA · JOINED", []string{"WELCOME TO ATELIER ANNA", "OPEN WORKSPACE"}},
		{KindTeamRequest, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Email: "anna@example.com", Link: "https://console.beta.lekalo.studio/"},
			"NEW TEAM · ATELIER ANNA", []string{"ATELIER ANNA", "beta.lekalo.studio/atelier-anna", "anna@example.com", "console.beta.lekalo.studio"}},
		{KindTeamApproved, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Link: "https://atelier-anna.beta.lekalo.studio/"},
			"ATELIER ANNA · APPROVED", []string{"OPEN WORKSPACE", "https://atelier-anna.beta.lekalo.studio/"}},
		{KindRestore, Payload{Code: "120934", Link: "https://beta.lekalo.studio/restore#token=jkl", Until: &until, Deleted: &deleted},
			"120 934 · RESTORE ACCOUNT", []string{"120 934", "restore#token=jkl", "UNTIL DEC 20, 2026", "DELETED NOV 20, 2026"}},
		{KindAccountDeleted, Payload{Link: "https://beta.lekalo.studio/restore", Until: &until},
			"ACCOUNT DELETED", []string{"UNTIL DEC 20, 2026", "https://beta.lekalo.studio/restore"}},
		{KindPasswordSet, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", From: "anna", Link: "https://atelier-anna.beta.lekalo.studio/"},
			"ATELIER ANNA · PASSWORD CHANGED", []string{"PASSWORD CHANGED", "TEAM: ATELIER ANNA", "CHANGED BY: ANNA", "SIGN IN"}},
	}
	for _, c := range cases {
		m, err := tpl.render(c.kind, c.p, "beta.lekalo.studio")
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		if m.Subject != c.subject {
			t.Fatalf("%s subject = %q, want %q", c.kind, m.Subject, c.subject)
		}
		if c.kind == KindJoinRequest && strings.Contains(strings.ToLower(m.Subject), c.p.Email) {
			t.Fatalf("join request subject contains the address: %q", m.Subject)
		}
		for _, w := range c.want {
			if !strings.Contains(m.Text, w) {
				t.Fatalf("%s text misses %q:\n%s", c.kind, w, m.Text)
			}
		}
		if !strings.Contains(m.HTML, strings.ReplaceAll(c.p.Link, "&", "&amp;")) || !strings.Contains(m.HTML, "beta.lekalo.studio") {
			t.Fatalf("%s html misses the link or base:\n%s", c.kind, m.HTML)
		}
	}
	// html escapes the team name.
	m, _ := tpl.render(KindInvite, Payload{TeamName: "<b>x</b>", Link: "https://x/join#token=1"}, "x")
	if strings.Contains(strings.ToLower(m.HTML), "<b>x</b>") {
		t.Fatal("team name not escaped in html")
	}
}

// The outbox kinds remain distinct, but the only visible difference is the instruction.
func TestSignUpLettersUseOneCodeOnlyTemplate(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	const base = "beta.lekalo.studio"
	var first Message
	for _, kind := range []string{KindVerify, KindJoinCode} {
		p := Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Code: "012345"}
		m, err := tpl.render(kind, p, base)
		if err != nil {
			t.Fatalf("%s without link: %v", kind, err)
		}
		if m.Subject != "012 345 · CONFIRM EMAIL" {
			t.Fatalf("%s subject = %q", kind, m.Subject)
		}
		for _, body := range []string{m.Text, m.HTML} {
			if !strings.Contains(body, "012 345") || !strings.Contains(body, "VALID FOR 24 HOURS") ||
				strings.Contains(body, `class="button"`) || strings.Contains(body, p.Slug) {
				t.Fatalf("%s: wrong code, expiry or unexpected action", kind)
			}
		}

		// Legacy links in pending outbox rows must have no effect on either format.
		p.Link = "https://beta.lekalo.studio/confirm#token=sample"
		if kind == KindJoinCode {
			p.Link = "https://beta.lekalo.studio/atelier-anna/join"
		}
		if queued, err := tpl.render(kind, p, base); err != nil || queued != m {
			t.Fatalf("%s: queued link changed output: %v", kind, err)
		}
		p.Code = ""
		if sendable(kind, p) {
			t.Fatalf("%s accepted a link alone", kind)
		}
		if kind == KindVerify {
			first = m
			continue
		}
		const join = "ENTER THIS CODE TO JOIN ATELIER ANNA."
		const register = "ENTER THIS CODE TO COMPLETE YOUR REGISTRATION."
		if strings.ReplaceAll(m.HTML, join, register) != first.HTML || strings.ReplaceAll(m.Text, join, register) != first.Text {
			t.Fatal("registration and join letters differ beyond the instruction")
		}
	}
}

// Conditional lines: «invited by» only with a name, the team
// under a reset's heading only when a team asked for it, and «If you weren’t expecting this email, you can ignore it.» above
// the footer of every letter someone may ask for with another person's address.
func TestLetterLines(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	const ignore = "IF YOU WEREN’T EXPECTING THIS EMAIL, YOU CAN IGNORE IT."
	until := time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC)
	render := func(kind string, p Payload) Message {
		t.Helper()
		m, err := tpl.render(kind, p, "beta.lekalo.studio")
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		return m
	}
	both := func(m Message, s string) bool { return strings.Contains(m.Text, s) && strings.Contains(m.HTML, s) }
	none := func(m Message, s string) bool { return !strings.Contains(m.Text, s) && !strings.Contains(m.HTML, s) }

	for _, c := range []struct {
		kind string
		p    Payload
		want bool
	}{
		{KindVerify, Payload{Code: "482913", Link: "l"}, true},
		{KindJoinCode, Payload{Code: "182736", TeamName: "Atelier Anna", Slug: "atelier-anna"}, true},
		{KindInvite, Payload{TeamName: "Atelier Anna", Link: "l"}, true},
		{KindReset, Payload{Code: "731054", Link: "l"}, true},
		{KindRestore, Payload{Code: "120934", Link: "l", Until: &until}, true},
		{KindJoinRequest, Payload{TeamName: "Atelier Anna", Slug: "atelier-anna", Email: "j@example.com", Link: "l"}, false},
		{KindJoinApproved, Payload{TeamName: "Atelier Anna", Link: "l"}, false},
		{KindTeamApproved, Payload{TeamName: "Atelier Anna", Link: "l"}, false},
		{KindAccountDeleted, Payload{Link: "l", Until: &until}, false},
		// A password changed by someone else is not a letter to ignore.
		{KindPasswordSet, Payload{TeamName: "Atelier Anna", From: "Anna K", Link: "l"}, false},
	} {
		m := render(c.kind, c.p)
		if c.want && !both(m, ignore) {
			t.Fatalf("%s misses the ignore line:\n%s\n%s", c.kind, m.Text, m.HTML)
		}
		if !c.want && !none(m, ignore) {
			t.Fatalf("%s carries the ignore line", c.kind)
		}
		// The footer stays last, under the ignore line.
		if c.want && strings.Index(m.Text, ignore) > strings.LastIndex(m.Text, "beta.lekalo.studio") {
			t.Fatalf("%s: the ignore line is below the footer:\n%s", c.kind, m.Text)
		}
	}

	// Invite: the team is named; «invited by» only with a name.
	named := render(KindInvite, Payload{TeamName: "Atelier Anna", From: "Anna K", Link: "l"})
	if !both(named, "INVITED BY ANNA K") || !both(named, "JOIN ATELIER ANNA") || named.Subject != "INVITATION TO JOIN ATELIER ANNA ON LEKALO STUDIO" {
		t.Fatalf("named invite:\n%s", named.Text)
	}
	bare := render(KindInvite, Payload{TeamName: "Atelier Anna", Link: "l"})
	if !none(bare, "INVITED BY") || !none(bare, "FROM ") {
		t.Fatalf("invite without a name has a sender line:\n%s", bare.Text)
	}

	// Show the actor separately only if the team owner has a display name.
	setNamed := render(KindPasswordSet, Payload{TeamName: "Atelier Anna", From: "Anna K", Link: "l"})
	if !both(setNamed, "ANNA K") || !both(setNamed, "ATELIER ANNA") || !both(setNamed, "CHANGED BY") {
		t.Fatalf("named password set:\n%s", setNamed.Text)
	}
	setBare := render(KindPasswordSet, Payload{TeamName: "Atelier Anna", From: "Atelier Anna", Link: "l"})
	if !both(setBare, "ATELIER ANNA") || !none(setBare, "CHANGED BY") {
		t.Fatalf("password set without a name:\n%s", setBare.Text)
	}

	// Reset: the team under the heading only when a team asked for it.
	self := render(KindReset, Payload{Code: "731054", Link: "l"})
	if !none(self, "REQUESTED BY") || !both(self, "RESET YOUR PASSWORD") {
		t.Fatalf("own reset:\n%s", self.Text)
	}
	team := render(KindReset, Payload{Code: "731054", Link: "l", TeamName: "Atelier & Co"})
	if !strings.Contains(team.Text, "RESET YOUR PASSWORD\nREQUESTED BY ATELIER & CO\n") ||
		!strings.Contains(team.HTML, "REQUESTED BY ATELIER &amp; CO") || team.Subject != "731 054 · RESET PASSWORD" {
		t.Fatalf("team reset:\n%s\n%s", team.Text, team.HTML)
	}
	if strings.Index(team.HTML, "REQUESTED BY") > strings.LastIndex(team.HTML, "731 054") { // the subject in <title> also has it
		t.Fatal("team reset: the team is below the code, not under the heading")
	}
}

func TestWorkspaceAndSecurityDetails(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	const team = "Atelier & Co"
	const link = "https://example.test/console"
	for _, tc := range []struct {
		kind       string
		payload    Payload
		want, omit string
	}{
		{KindTeamRequest, Payload{Link: link, TeamName: team, Slug: "atelier"}, "REVIEW REQUEST", "REQUESTED BY"},
		{KindTeamApproved, Payload{Link: link, TeamName: team, Slug: "atelier"}, "OPEN WORKSPACE", "REVIEW REQUEST"},
		{KindPasswordSet, Payload{Link: link, TeamName: team, From: team, Slug: "atelier"}, "SIGN IN", "CHANGED BY"},
		{KindPasswordChanged, Payload{Link: link}, "RESET PASSWORD", "SIGN IN"},
	} {
		m, err := tpl.render(tc.kind, tc.payload, "beta.lekalo.studio")
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{m.Text, m.HTML} {
			if !strings.Contains(body, tc.want) || strings.Contains(body, tc.omit) || strings.Count(body, link) != 1 {
				t.Errorf("%s: wrong action or extra detail", tc.kind)
			}
			if tc.payload.Slug != "" && strings.Count(body, "beta.lekalo.studio/atelier") != 1 {
				t.Errorf("%s: missing or duplicate workspace address", tc.kind)
			}
		}
		if tc.payload.TeamName != "" && (!strings.Contains(m.HTML, "ATELIER &amp; CO") || !strings.Contains(m.Text, strings.ToUpper(team))) {
			t.Errorf("%s: missing or unescaped team", tc.kind)
		}
	}
}

// A PLATFORM_MAIL_FROM with only an address is sent under «lekalo»; a named one is left as set.
func TestSenderFrom(t *testing.T) {
	for in, want := range map[string]string{
		"no-reply@lekalo.studio":           "lekalo <no-reply@lekalo.studio>",
		" <no-reply@lekalo.studio> ":       "lekalo <no-reply@lekalo.studio>",
		"lekalo <no-reply@lekalo.studio>":  "lekalo <no-reply@lekalo.studio>",
		"Lekalo Beta <beta@lekalo.studio>": "Lekalo Beta <beta@lekalo.studio>",
		"":                                 "",
		"not an address":                   "not an address",
	} {
		if got := senderFrom(in); got != want {
			t.Fatalf("senderFrom(%q) = %q, want %q", in, got, want)
		}
	}
	w, err := New(&sqlx.DB{}, nil, Config{From: "no-reply@lekalo.studio"})
	if err != nil {
		t.Fatal(err)
	}
	if w.cfg.From != "lekalo <no-reply@lekalo.studio>" {
		t.Fatalf("worker from = %q", w.cfg.From)
	}
}

func TestRenderRefusesIncompletePayload(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		kind string
		p    Payload
	}{{KindVerify, Payload{Link: "l"}}, {KindReset, Payload{Link: "l"}}, {KindInvite, Payload{Link: "l"}},
		{KindJoinCode, Payload{Link: "l", TeamName: "x"}}, {KindJoinCode, Payload{Link: "l", Code: "123456"}},
		{KindJoinRequest, Payload{Link: "l", TeamName: "x", Email: "a@x.io"}},
		{KindJoinRequest, Payload{Link: "l", TeamName: "x", Slug: "x"}}, {KindJoinApproved, Payload{Link: "l"}},
		{KindTeamRequest, Payload{Link: "l", TeamName: "x"}}, {KindTeamApproved, Payload{Link: "l"}},
		{KindRestore, Payload{Link: "l", Code: "123456"}}, {KindRestore, Payload{Link: "l", Until: &time.Time{}}},
		{KindAccountDeleted, Payload{Link: "l"}}, {KindPasswordSet, Payload{Link: "l", TeamName: "x"}},
		{KindPasswordSet, Payload{Link: "l", From: "anna"}}, {"nope", Payload{Link: "l", Code: "123456"}}} {
		if _, err := tpl.render(c.kind, c.p, "b"); err == nil {
			t.Fatalf("%s: want an error", c.kind)
		}
	}
	// An error never carries the secret.
	_, err = tpl.render("nope", Payload{Link: "https://x/confirm#token=SECRET", Code: "999111"}, "b")
	if err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "999111") {
		t.Fatalf("error leaks a secret: %v", err)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate(strings.Repeat("a", maxErrorLen+10)); len(got) != maxErrorLen {
		t.Fatalf("len = %d", len(got))
	}
	if truncate("short") != "short" {
		t.Fatal("short changed")
	}
}

func TestJoinLetterSuppression(t *testing.T) {
	if !SuppressionApplies(KindJoinCode) {
		t.Fatal("join code must honour suppression")
	}
	for _, kind := range []string{KindJoinRequest, KindJoinApproved} {
		if SuppressionApplies(kind) {
			t.Fatalf("%s must reach an existing account", kind)
		}
	}
}

func TestPermanentErrorUnwraps(t *testing.T) {
	h := &mail.HTTPSendError{StatusCode: 422, Body: "bad"}
	var e error = &PermanentError{Err: h}
	var got *mail.HTTPSendError
	if !errors.As(e, &got) || got.StatusCode != 422 {
		t.Fatal("unwrap")
	}
}

func TestNewResendSenderNeedsKey(t *testing.T) {
	if _, err := NewResendSender("  "); err == nil {
		t.Fatal("want error without a key")
	}
	if _, err := NewResendSender("re_test"); err != nil {
		t.Fatal(err)
	}
	_ = context.Background()
}
