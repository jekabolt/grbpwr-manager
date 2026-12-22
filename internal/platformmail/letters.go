package platformmail

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
)

// White mark from the public site's lekalo-mark.svg, exported at 96px on the header background.
//
//go:embed templates/lekalo-mark.png
var markPNG []byte

//go:embed templates/*.gohtml
var templateFS embed.FS

type templates struct {
	html *htmltemplate.Template
	text *texttemplate.Template
}

func parseTemplates() (*templates, error) {
	// html/template strips HTML comments. Keep the two static Outlook width
	// guards, without marking any payload or rendered copy as trusted HTML.
	h, err := htmltemplate.New("layout.html.gohtml").Funcs(htmltemplate.FuncMap{
		"upper": strings.ToUpper,
		"outlookStart": func() htmltemplate.HTML {
			return `<!--[if mso]><table role="presentation" width="560" cellpadding="0" cellspacing="0" border="0"><tr><td><![endif]-->`
		},
		"outlookEnd": func() htmltemplate.HTML { return `<!--[if mso]></td></tr></table><![endif]-->` },
	}).ParseFS(templateFS, "templates/layout.html.gohtml")
	if err != nil {
		return nil, fmt.Errorf("platformmail: parse html: %w", err)
	}
	x, err := texttemplate.New("layout.txt.gohtml").Funcs(texttemplate.FuncMap{"upper": strings.ToUpper}).ParseFS(templateFS, "templates/layout.txt.gohtml")
	if err != nil {
		return nil, fmt.Errorf("platformmail: parse text: %w", err)
	}
	return &templates{html: h, text: x}, nil
}

type letterFact struct{ Label, Value string }

// Both formats share the copy. Only a letter with an explicit action may print
// its link, even when an older outbox row contains extra fields.
type letterData struct {
	Subject, Section, Title, Detail, Intro string
	Address, Code, Action, Link, Validity  string
	Site, Contact                          string
	Company, Street, City, Registration    string
	Groups                                 []TaskGroup
	Ignore                                 bool
	JoinCode                               bool
	WorkspaceName                          string
	Facts                                  []letterFact
	GuidanceTitle, Guidance                string
}

// Show the workspace address once, alongside the team it identifies.
func (d *letterData) addTeamFacts(team string) {
	d.Facts = append(d.Facts, letterFact{"Team", team})
	if d.Address != "" {
		d.Facts = append(d.Facts, letterFact{"Workspace", d.Address})
		d.Address = ""
	}
}

// Only requests a stranger could make on the recipient's behalf can be ignored.
var ignoreLine = map[string]bool{KindVerify: true, KindJoinCode: true, KindInvite: true, KindReset: true, KindRestore: true, KindEmailAdd: true}

func day(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format("Jan 2, 2006")
}

// operatorEvents are the operator_alert lines by event.
var operatorEvents = map[string]struct{ subject, title string }{
	"setup":    {"app set up", "Authenticator app set up"},
	"reset":    {"app reset", "Authenticator app reset"},
	"recovery": {"recovery code used", "Recovery code used"},
}

// spaced renders a six-digit code as the letter shows it: "482 913".
func spaced(code string) string {
	if len(code) != 6 {
		return code
	}
	return code[:3] + " " + code[3:]
}

func (t *templates) render(kind string, p Payload, base string) (Message, error) {
	d := letterData{
		Site: platformurl.Root(base, "/", nil, ""), Contact: "hello@lekalo.studio",
		Company: "GRBPWR LIMITED", Street: "167–169 GREAT PORTLAND STREET", City: "LONDON W1W 5PF", Registration: "NO.17015705",
		Section: "Account", Ignore: ignoreLine[kind],
	}
	if !sendable(kind, p) {
		return Message{}, fmt.Errorf("platformmail: unknown or incomplete letter %q", kind)
	}
	if p.Slug != "" && base != "" {
		d.Address = strings.TrimSuffix(strings.TrimPrefix(platformurl.Workspace(base, p.Slug, "/", nil, ""), "https://"), "/")
	}
	switch kind {
	case KindVerify:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: verify letter without a code")
		}
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · confirm email"
		d.Title = "Confirm your email"
		d.Intro = "Verify this address to continue setting up your Lekalo account."
		d.Action = "Confirm email"
	case KindReset:
		if p.Code == "" {
			return Message{}, errors.New("platformmail: reset letter without a code")
		}
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · reset password"
		d.Title = "Reset your password"
		if p.TeamName != "" {
			d.Detail = "requested by " + p.TeamName
		}
		d.Intro = "We received a request to reset the password for your Lekalo account."
		d.Action = "Set new password"
	case KindInvite:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: invite letter without a team")
		}
		d.Subject = "Invitation to join " + p.TeamName + " on Lekalo Studio"
		d.Section = "Invitation"
		d.Title = "Join " + p.TeamName
		d.Intro = "Accept this invitation to access the team’s workspace on Lekalo Studio."
		if p.From != "" {
			d.Detail = "invited by " + p.From
		}
		d.Action = "Accept invitation"
	case KindJoinCode:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: join code letter without a team")
		}
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · join " + p.TeamName
		d.Section = "Workspace"
		d.JoinCode = true
		d.Title = "Confirm your email"
		d.Intro = "Enter this code on the join page for " + p.TeamName + "."
		// The join page is already open. The workspace address isn't a way back to it.
		d.Address = ""
	case KindJoinRequest:
		if p.TeamName == "" || p.Slug == "" || p.Email == "" {
			return Message{}, errors.New("platformmail: join request letter without a team or email")
		}
		d.Subject = "join request · " + p.TeamName
		d.Section = "Workspace"
		d.Title = "Access request"
		d.Intro = p.Email + " asked to join " + p.TeamName + ". Review the request to approve or decline it."
		d.Action = "Review requests"
	case KindJoinApproved:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: join approved letter without a team")
		}
		d.Subject = p.TeamName + " · joined"
		d.Section = "Workspace"
		d.Title = "Welcome to " + p.TeamName
		d.Intro = "Your request to join the team was approved. You can now open the workspace."
		d.Action = "Open workspace"
	case KindTeamRequest:
		if p.TeamName == "" || p.Slug == "" {
			return Message{}, errors.New("platformmail: team request letter without a team")
		}
		d.Subject = "new team · " + p.TeamName
		d.Section = "Console"
		d.Title = "New team request"
		d.Intro = "Approve or decline the request in the console."
		d.addTeamFacts(p.TeamName)
		if p.Email != "" {
			d.Facts = append(d.Facts, letterFact{"Requested by", p.Email})
		}
		d.Action = "Review request"
	case KindTeamApproved:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: team approved letter without a team")
		}
		d.Subject = p.TeamName + " · approved"
		d.Section = "Workspace"
		d.Title = "Your workspace is ready"
		d.WorkspaceName = p.TeamName
		d.Intro = "As the owner, you can now invite teammates and manage their access."
		d.Action = "Open workspace"
	case KindRestore:
		if p.Code == "" || day(p.Until) == "" {
			return Message{}, errors.New("platformmail: restore letter without a code or a date")
		}
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · restore account"
		d.Title = "Restore your account"
		if deleted := day(p.Deleted); deleted != "" {
			d.Detail = "deleted " + deleted
		}
		d.Intro = "You have until " + day(p.Until) + " to restore your account."
		d.Action = "Restore account"
	case KindPasswordSet:
		if p.TeamName == "" || p.From == "" {
			return Message{}, errors.New("platformmail: password set letter without a team or a name")
		}
		d.Subject = p.TeamName + " · password changed"
		d.Section = "Security"
		d.Title = "Password changed"
		d.Intro = "A team owner set a new password for your Lekalo account."
		d.addTeamFacts(p.TeamName)
		if p.From != p.TeamName {
			d.Facts = append(d.Facts, letterFact{"Changed by", p.From})
		}
		d.GuidanceTitle = "Unexpected change?"
		d.Guidance = "Check with the owner before you sign in."
		d.Action = "Sign in"
	case KindPasswordChanged:
		d.Subject = "password changed"
		d.Section = "Security"
		d.Title = "Password changed"
		d.Intro = "If you made this change, no action is needed."
		d.GuidanceTitle = "Didn’t make this change?"
		d.Guidance = "Reset your password now to secure your account."
		d.Action = "Reset password"
	case KindEmailAdd:
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · confirm email"
		d.Title = "Confirm your email"
		d.Intro = "Enter this code in your profile to add this email address to your account."
	case KindAccountDeleted:
		if day(p.Until) == "" {
			return Message{}, errors.New("platformmail: account deleted letter without a date")
		}
		d.Subject = "account deleted"
		d.Title = "Account deleted"
		d.Intro = "You can restore your Lekalo account until " + day(p.Until) + ". After that, deletion is permanent."
		d.Action = "Restore account"
	case KindOperatorSetup:
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · console setup"
		d.Section = "Console"
		d.Title = "Set up your authenticator"
		d.Intro = "Enter this code in the console to start setting up your authenticator app. Keep the code private."
	case KindOperatorAlert:
		event, ok := operatorEvents[p.Event]
		if !ok || p.Email == "" {
			return Message{}, errors.New("platformmail: operator alert letter without an event or an email")
		}
		d.Subject = "console · " + event.subject
		d.Section = "Console"
		d.Title = event.title
		d.Intro = "This activity was recorded for " + p.Email + ". If you don’t recognize it, contact the other console operators immediately."
		if p.From != "" {
			d.Detail = "by " + p.From
		}
	case KindTaskDigest, KindTaskDue:
		if len(p.Groups) == 0 || p.Event == "" {
			return Message{}, errors.New("platformmail: task letter without tasks or a subject")
		}
		d.Section, d.Groups, d.Detail = "Tasks", p.Groups, p.TeamName
		d.Address = ""
		if kind == KindTaskDigest {
			d.Subject = p.TeamName + " · " + p.Event
			d.Title, d.Action = "Your daily overview", "Open tasks"
		} else {
			d.Subject = "due tomorrow · " + p.Event
			d.Title, d.Action = "Task reminder", "Open task"
		}
	default:
		return Message{}, fmt.Errorf("platformmail: unknown template %q", kind)
	}
	if d.Action != "" {
		d.Link = p.Link
	}
	if expiry := letterTable[kind].expiry; expiry > 0 {
		unit, label := time.Minute, "minute"
		if expiry%time.Hour == 0 {
			unit, label = time.Hour, "hour"
		}
		if expiry > 24*time.Hour && expiry%(24*time.Hour) == 0 {
			unit, label = 24*time.Hour, "day"
		}
		amount := expiry / unit
		if amount != 1 {
			label += "s"
		}
		d.Validity = fmt.Sprintf("Valid for %d %s", amount, label)
	}
	var hb, tb bytes.Buffer
	if err := t.html.Execute(&hb, d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s html: %w", kind, err)
	}
	if err := t.text.Execute(&tb, d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s text: %w", kind, err)
	}
	return Message{Subject: d.Subject, HTML: hb.String(), Text: tb.String()}, nil
}
