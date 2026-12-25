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
	WorkspaceName                          string
	Facts                                  []letterFact
	GuidanceTitle, Guidance                string
}

// Show the workspace address once, alongside the team it identifies.
func (d *letterData) addTeamFacts(team string) {
	d.Facts = append(d.Facts, letterFact{"Team", strings.ToUpper(team)})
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
	return strings.ToUpper(t.UTC().Format("Jan 2, 2006"))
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
	case KindVerify, KindJoinCode:
		// The recipient enters the code on the open form. Never render an
		// action or workspace address, even for queued rows carrying a link.
		d.Address = ""
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · confirm email"
		d.Title = "Confirm your email"
		d.Intro = "ENTER THIS CODE TO COMPLETE YOUR REGISTRATION."
		if kind == KindJoinCode {
			if p.TeamName == "" {
				return Message{}, errors.New("platformmail: join code letter without a team")
			}
			d.Intro = "ENTER THIS CODE TO JOIN " + strings.ToUpper(p.TeamName) + "."
		}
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
		d.Intro = "WE RECEIVED A REQUEST TO RESET THE PASSWORD FOR YOUR LEKALO ACCOUNT."
		d.Action = "Set new password"
	case KindInvite:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: invite letter without a team")
		}
		d.Subject = "Invitation to join " + p.TeamName + " on Lekalo Studio"
		d.Section = "Invitation"
		d.Title = "Join " + p.TeamName
		d.Intro = "ACCEPT THIS INVITATION TO ACCESS THE TEAM’S WORKSPACE ON LEKALO STUDIO."
		if p.From != "" {
			d.Detail = "invited by " + p.From
		}
		d.Action = "Accept invitation"
	case KindJoinRequest:
		if p.TeamName == "" || p.Slug == "" || p.Email == "" {
			return Message{}, errors.New("platformmail: join request letter without a team or email")
		}
		d.Subject = "join request · " + p.TeamName
		d.Section = "Workspace"
		d.Title = "Access request"
		d.Intro = p.Email + " ASKED TO JOIN " + strings.ToUpper(p.TeamName) + ". REVIEW THE REQUEST TO APPROVE OR DECLINE IT."
		d.Action = "Review requests"
	case KindJoinApproved:
		if p.TeamName == "" {
			return Message{}, errors.New("platformmail: join approved letter without a team")
		}
		d.Subject = p.TeamName + " · joined"
		d.Section = "Workspace"
		d.Title = "Welcome to " + p.TeamName
		d.Intro = "YOUR REQUEST TO JOIN THE TEAM WAS APPROVED. YOU CAN NOW OPEN THE WORKSPACE."
		d.Action = "Open workspace"
	case KindTeamRequest:
		if p.TeamName == "" || p.Slug == "" {
			return Message{}, errors.New("platformmail: team request letter without a team")
		}
		d.Subject = "new team · " + p.TeamName
		d.Section = "Console"
		d.Title = "New team request"
		d.Intro = "APPROVE OR DECLINE THE REQUEST IN THE CONSOLE."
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
		d.Intro = "AS THE OWNER, YOU CAN NOW INVITE TEAMMATES AND MANAGE THEIR ACCESS."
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
		d.Intro = "YOU HAVE UNTIL " + day(p.Until) + " TO RESTORE YOUR ACCOUNT."
		d.Action = "Restore account"
	case KindPasswordSet:
		if p.TeamName == "" || p.From == "" {
			return Message{}, errors.New("platformmail: password set letter without a team or a name")
		}
		d.Subject = p.TeamName + " · password changed"
		d.Section = "Security"
		d.Title = "Password changed"
		d.Intro = "A TEAM OWNER SET A NEW PASSWORD FOR YOUR LEKALO ACCOUNT."
		d.addTeamFacts(p.TeamName)
		if p.From != p.TeamName {
			d.Facts = append(d.Facts, letterFact{"Changed by", strings.ToUpper(p.From)})
		}
		d.GuidanceTitle = "Unexpected change?"
		d.Guidance = "Check with the owner before you sign in."
		d.Action = "Sign in"
	case KindPasswordChanged:
		d.Subject = "password changed"
		d.Section = "Security"
		d.Title = "Password changed"
		d.Intro = "IF YOU MADE THIS CHANGE, NO ACTION IS NEEDED."
		d.GuidanceTitle = "Didn’t make this change?"
		d.Guidance = "Reset your password now to secure your account."
		d.Action = "Reset password"
	case KindEmailAdd:
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · confirm email"
		d.Title = "Confirm your email"
		d.Intro = "ENTER THIS CODE IN YOUR PROFILE TO ADD THIS EMAIL ADDRESS TO YOUR ACCOUNT."
	case KindAccountDeleted:
		if day(p.Until) == "" {
			return Message{}, errors.New("platformmail: account deleted letter without a date")
		}
		d.Subject = "account deleted"
		d.Title = "Account deleted"
		d.Intro = "YOU CAN RESTORE YOUR LEKALO ACCOUNT UNTIL " + day(p.Until) + ". AFTER THAT, DELETION IS PERMANENT."
		d.Action = "Restore account"
	case KindOperatorSetup:
		d.Code = spaced(p.Code)
		d.Subject = d.Code + " · console setup"
		d.Section = "Console"
		d.Title = "Set up your authenticator"
		d.Intro = "ENTER THIS CODE IN THE CONSOLE TO START SETTING UP YOUR AUTHENTICATOR APP. KEEP THE CODE PRIVATE."
	case KindOperatorAlert:
		event, ok := operatorEvents[p.Event]
		if !ok || p.Email == "" {
			return Message{}, errors.New("platformmail: operator alert letter without an event or an email")
		}
		d.Subject = "console · " + event.subject
		d.Section = "Console"
		d.Title = event.title
		d.Intro = "THIS ACTIVITY WAS RECORDED FOR " + p.Email + ". IF YOU DON’T RECOGNIZE IT, CONTACT THE OTHER CONSOLE OPERATORS IMMEDIATELY."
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
	// Both formats use capitals, including the inbox preview. Intro copy
	// is capitalized at construction so embedded email addresses stay intact.
	d.Subject = strings.ToUpper(d.Subject)
	d.Detail = strings.ToUpper(d.Detail)
	d.Validity = strings.ToUpper(d.Validity)
	d.Guidance = strings.ToUpper(d.Guidance)
	d.WorkspaceName = strings.ToUpper(d.WorkspaceName)
	var hb, tb bytes.Buffer
	if err := t.html.Execute(&hb, d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s html: %w", kind, err)
	}
	if err := t.text.Execute(&tb, d); err != nil {
		return Message{}, fmt.Errorf("platformmail: render %s text: %w", kind, err)
	}
	return Message{Subject: d.Subject, HTML: hb.String(), Text: tb.String()}, nil
}
