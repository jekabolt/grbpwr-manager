package platformmail

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jekabolt/grbpwr-manager/openapi/gen/resend"
)

// Set LEKALO_MAIL_PREVIEW to an output directory to inspect the actual HTML
// and plain text locally, with sample data only. No worker or sender is used.
func TestLetterPreviews(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("LEKALO_MAIL_PREVIEW")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	until := time.Date(2027, 1, 18, 0, 0, 0, 0, time.UTC)
	deleted := until.AddDate(0, 0, -30)
	const link = "https://example.invalid/preview#token=sample"
	const code = "482913"
	const email = "anna@example.com"
	const team = "grbpwr"
	const slug = "grbpwr"
	groups := []TaskGroup{
		{Name: "overdue", Count: "1", Red: true, Rows: []TaskLine{{Ticker: "PRD-28", Title: "Check sleeve measurements", Note: "dec 21"}}},
		{Name: "today", Count: "2", Rows: []TaskLine{{Ticker: "DES-37", Title: "Review the jacket’s lining and seam allowances", Note: "dec 22"}, {Ticker: "PRD-30", Title: "Approve fabric swatches", Note: "dec 22"}}},
		{Name: "inbox", Count: "1 unread", Rows: []TaskLine{{Ticker: "DES-11", Title: "Anna mentioned you"}}},
	}
	examples := map[string]Payload{
		KindInvite:          {Link: link, TeamName: team, Slug: slug},
		KindJoinApproved:    {Link: link, TeamName: team, Slug: slug},
		KindJoinCode:        {Code: code, TeamName: team, Slug: slug},
		KindJoinRequest:     {Link: link, TeamName: team, Slug: slug, Email: email},
		KindTeamApproved:    {Link: link, TeamName: team, Slug: slug},
		KindTeamRequest:     {Link: link, TeamName: team, Slug: slug, Email: email},
		KindVerify:          {Code: code, TeamName: team, Slug: slug},
		KindEmailAdd:        {Code: code},
		KindReset:           {Code: code, Link: link},
		KindPasswordSet:     {Link: link, TeamName: team, Slug: slug, From: "Anna K"},
		KindPasswordChanged: {Link: link},
		KindRestore:         {Code: code, Link: link, Until: &until, Deleted: &deleted},
		KindAccountDeleted:  {Link: link, Until: &until},
		KindOperatorSetup:   {Code: code},
		KindOperatorAlert:   {Event: "reset", Email: email, From: "Alex"},
		KindTaskDigest:      {Link: link, TeamName: team, Event: "1 overdue, 2 today, 1 unread", Groups: groups},
		KindTaskDue:         {Link: link, TeamName: team, Event: "DES-45 Review the final sample", Groups: []TaskGroup{{Name: "due tomorrow", Count: "dec 23", Rows: []TaskLine{{Ticker: "DES-45", Title: "Review the final sample", Note: "in progress"}}}}},
	}
	gallery := map[string]Message{}
	for _, k := range letterKinds {
		t.Run(k, func(t *testing.T) {
			p, ok := examples[k]
			if !ok {
				t.Fatal("missing example")
			}
			m, err := tpl.render(k, p, "beta.lekalo.studio")
			if err != nil {
				t.Fatal(err)
			}
			if m.Subject == "" || !strings.Contains(m.HTML, "<h1 ") || strings.Contains(m.HTML, "ZgotmplZ") {
				t.Fatal("missing subject, heading or unsafe template output")
			}
			// Check the actual copy, not a CSS transformation. Addresses keep their case.
			for _, word := range strings.Fields(m.Subject + " " + m.Text) {
				if strings.HasPrefix(word, "https://") || word == "beta.lekalo.studio/"+slug || strings.TrimSuffix(word, ".") == email {
					continue
				}
				if word != strings.ToUpper(word) {
					t.Fatalf("expected uppercase copy, found %q", word)
				}
			}
			if p.Email != "" && (!strings.Contains(m.HTML, p.Email) || !strings.Contains(m.Text, p.Email)) {
				t.Fatal("email address changed during rendering")
			}
			// All code letters must use the same block, with or without a primary action.
			if p.Code != "" {
				var block bytes.Buffer
				if err := tpl.html.ExecuteTemplate(&block, "verification-code", letterData{Code: spaced(p.Code)}); err != nil {
					t.Fatal(err)
				}
				if strings.Count(m.HTML, strings.TrimSpace(block.String())) != 1 {
					t.Fatal("expected one standard verification code")
				}
			}
			// A code is an alternative only when the letter also offers a button.
			hasChoice := p.Code != "" && letterTable[k].needs == needLink
			if strings.Contains(m.HTML, "OR ENTER THIS CODE") != hasChoice ||
				strings.Contains(m.Text, "OR ENTER THIS CODE") != hasChoice {
				t.Fatal("incorrect instructions for code entry")
			}
			if hasChoice && (strings.Index(m.HTML, link) > strings.LastIndex(m.HTML, spaced(p.Code)) ||
				strings.Index(m.Text, link) > strings.LastIndex(m.Text, spaced(p.Code))) {
				t.Fatal("primary action must precede the code")
			}
			if !strings.Contains(m.HTML, `src="cid:lekalo-mark"`) {
				t.Fatal("missing inline logo")
			}
			if !strings.Contains(m.HTML, `href="mailto:hello@lekalo.studio"`) || !strings.Contains(m.HTML, ">HELLO@LEKALO.STUDIO</a>") || !strings.Contains(m.Text, "HELLO@LEKALO.STUDIO") {
				t.Fatal("missing contact address or mailto link")
			}
			for _, address := range []string{"https://beta.lekalo.studio/", "https://beta.lekalo.studio/help", "https://beta.lekalo.studio/terms", "https://beta.lekalo.studio/privacy"} {
				if !strings.Contains(m.HTML, address+`"`) || !strings.Contains(m.Text, address) {
					t.Fatalf("missing footer address %s", address)
				}
			}
			for _, detail := range []string{"LEKALO STUDIO", "BY GRBPWR LIMITED", "167–169 GREAT PORTLAND STREET", "LONDON W1W 5PF", "NO.17015705"} {
				if !strings.Contains(m.HTML, detail) || !strings.Contains(m.Text, detail) {
					t.Fatalf("missing footer detail %s", detail)
				}
			}
			// A local preview has no MIME attachments. Embed the very same PNG for the browser.
			m.HTML = strings.Replace(m.HTML, "cid:lekalo-mark", "data:image/png;base64,"+base64.StdEncoding.EncodeToString(markPNG), 1)
			gallery[k] = m
			for ext, body := range map[string]string{".html": m.HTML, ".txt": m.Text} {
				if !strings.Contains(body, "beta.lekalo.studio") || strings.Contains(body, link) != (letterTable[k].needs == needLink) || strings.Contains(body, "482 913") != (p.Code != "") {
					t.Fatalf("%s: wrong footer, action or code", ext)
				}
				if strings.Contains(body, "VALID FOR ") != (letterTable[k].expiry > 0) {
					t.Fatalf("%s: wrong expiry", ext)
				}
				if dir != "" {
					if err := os.WriteFile(filepath.Join(dir, k+ext), []byte(body), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}

	if dir != "" && !t.Failed() {
		page, err := template.ParseFiles("testdata/gallery.html")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := page.Execute(&out, gallery); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.html"), out.Bytes(), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// Exercise the same provider client the outbox uses, against a local endpoint.
func TestInviteDeliveryFormats(t *testing.T) {
	tpl, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	const link = "https://beta.lekalo.studio/grbpwr/join#token=sample&team=grbpwr"
	m, err := tpl.render(KindInvite, Payload{Link: link, TeamName: "Atelier & Co", Slug: "grbpwr"}, "beta.lekalo.studio")
	if err != nil {
		t.Fatal(err)
	}
	m.From, m.To = senderFrom("no-reply@example.com"), "anna@example.com"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req resend.SendEmailRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Subject != m.Subject || req.From != m.From || len(req.To) != 1 || req.To[0] != m.To {
			t.Error("unexpected envelope")
		}
		if req.Html == nil || *req.Html != m.HTML || !strings.Contains(*req.Html, `href="https://beta.lekalo.studio/grbpwr/join#token=sample&amp;team=grbpwr"`) || !strings.Contains(*req.Html, "VALID FOR 7 DAYS") {
			t.Error("missing HTML invitation, expiry or token link")
		}
		if req.Attachments == nil || len(*req.Attachments) != 1 {
			t.Error("missing embedded logo")
		} else {
			a := (*req.Attachments)[0]
			if a.ContentId == nil || *a.ContentId != "lekalo-mark" || a.Content == nil {
				t.Error("incorrect logo attachment")
			} else if b, err := a.Content.Bytes(); err != nil || !bytes.Equal(b, markPNG) {
				t.Error("incorrect logo bytes")
			}
		}
		if req.Text == nil || *req.Text != m.Text || !strings.Contains(*req.Text, link) {
			t.Error("missing text invitation or token link")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"test-invite"}`))
	}))
	defer srv.Close()
	cli, err := resend.NewClient(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	id, err := (&resendSender{cli: cli}).SendID(t.Context(), m, "preview-invite")
	if err != nil || id != "test-invite" {
		t.Fatalf("send: %q, %v", id, err)
	}
}
