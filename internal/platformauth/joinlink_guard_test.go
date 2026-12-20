package platformauth

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/platformurl"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
	"github.com/jekabolt/grbpwr-manager/proto/gen/auth"
)

func TestPlatformAuthAddressStyles(t *testing.T) {
	original := platformurl.WorkspaceStyle
	t.Cleanup(func() { platformurl.WorkspaceStyle = original })
	s := &Service{base: "beta.lekalo.studio"}

	platformurl.WorkspaceStyle = platformurl.SubdomainStyle
	if got := s.rootURL("/confirm", "token", "x"); got != "https://beta.lekalo.studio/confirm#token=x" {
		t.Fatalf("root link = %q", got)
	}
	if got := s.joinRequestLink("grbpwr"); got != "https://grbpwr.beta.lekalo.studio/workspace#people" {
		t.Fatalf("subdomain join request = %q", got)
	}

	platformurl.WorkspaceStyle = platformurl.PathStyle
	if got := s.rootURL("/confirm", "token", "x"); got != "https://beta.lekalo.studio/confirm#token=x" {
		t.Fatalf("path-style root link = %q", got)
	}
	if got := s.joinRequestLink("grbpwr"); got != "https://beta.lekalo.studio/grbpwr/workspace#people" {
		t.Fatalf("path join request = %q", got)
	}
	_, letter, err := s.letter(PurposeVerifyJoin, "person@example.test", time.Hour, time.Now())(7,
		&platformstore.TeamBrief{ID: 1, Slug: "grbpwr", Name: "GRBPWR"})
	// The join code letter is the code alone in either style: a link to the team's /join opens
	// without the shared link's key and reads «link expired».
	if err != nil || letter.Template != "join_code" || letter.Code == "" || letter.Link != "" {
		t.Fatalf("join code letter = %q, code set %t, link %q, %v", letter.Template, letter.Code != "", letter.Link, err)
	}
}

// A sign-up through a team join link passes the same proof-of-work gate as a plain sign-up: with
// the check enforced and no proof sent, it is refused and writes no account.
func TestJoinSignUpRunsProofOfWork(t *testing.T) {
	f := newFlow(t)
	f.svc.guard.cfg.BotCheck = BotCheckEnforce
	ctx := tenant.With(context.Background(), tenant.Team{ID: 1})
	_, err := f.svc.SignUp(ctx, &auth.SignUpRequest{
		Email: "bot-join@x.io", Password: "join-password-1", Name: "Bot Join", TermsAccepted: true, JoinLink: "any-link",
	})
	if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != "bot_check" {
		t.Fatalf("join sign-up without proof = %v", err)
	}
	var n int
	if err := f.st.DB().QueryRow(`SELECT COUNT(*) FROM platform_user WHERE email = 'bot-join@x.io'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("join sign-up without proof wrote %d accounts (%v)", n, err)
	}
}

// The join path has its own per-IP budget (MaxJoinsPerIPHr), apart from the workspace sign-up one:
// a studio office is one address, so the sixth join from it in an hour still gets its letter, the
// budget runs out with a visible join_rate_limited (never a silent success without a letter), and a
// workspace sign-up from the same address is not refused because of the joins.
func TestJoinSignUpHasItsOwnIPBudget(t *testing.T) {
	j := newJoinTeam(t, "office-team")
	link, err := j.st.SetJoinLinkEnabled(context.Background(), platformstore.JoinLinkChange{
		TeamID: j.teamID, Actor: platformstore.Actor{UserID: j.ownerID}, IP: "10.6.0.1", Now: time.Now(),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	token := platformstore.JoinLinkToken(j.svc.pepper, link.TeamID, link.Gen, link.Nonce)
	office := tenant.With(ctxFrom("10.9.0.1", ""), tenant.Team{ID: j.teamID})
	join := func(i int) error {
		_, err := j.svc.SignUp(office, &auth.SignUpRequest{
			Email: fmt.Sprintf("person%d@office.io", i), Password: "join-password-1", Name: "Office Person",
			TermsAccepted: true, JoinLink: token,
		})
		return err
	}
	for i := 1; i <= MaxJoinsPerIPHr; i++ {
		if err := join(i); err != nil {
			t.Fatalf("join sign-up %d from one office address = %v", i, err)
		}
		if i == MaxSignUpsPerIPHr+1 || i == MaxJoinsPerIPHr {
			if n := j.count(`SELECT COUNT(*) FROM platform_email WHERE to_email = ? AND template = 'join_code'`,
				fmt.Sprintf("person%d@office.io", i)); n != 1 {
				t.Fatalf("join sign-up %d from one office address sent %d letters", i, n)
			}
		}
	}
	err = join(MaxJoinsPerIPHr + 1)
	if status.Code(err) != codes.ResourceExhausted || status.Convert(err).Message() != "join_rate_limited" {
		t.Fatalf("join sign-up over the office budget = %v", err)
	}
	if n := j.count(`SELECT COUNT(*) FROM platform_user WHERE email = ?`, fmt.Sprintf("person%d@office.io", MaxJoinsPerIPHr+1)); n != 0 {
		t.Fatalf("a refused join sign-up wrote %d accounts", n)
	}
	if _, err := j.svc.SignUp(ctxFrom("10.9.0.1", ""), &auth.SignUpRequest{
		Email: "founder@studio.io", Password: "owner-password-1", TeamName: "own studio", TeamSlug: "own-studio", TermsAccepted: true,
	}); err != nil {
		t.Fatalf("workspace sign-up after the office joins = %v", err)
	}
	if kind, _, _ := j.lastLetter("founder@studio.io"); kind != "verify" {
		t.Fatalf("workspace sign-up after the office joins sent %q, want a verify letter", kind)
	}
}

// joinCode is the code of the newest join_code letter to the address.
func (j *joinTeam) joinCode(to string) string {
	j.t.Helper()
	var payload []byte
	if err := j.st.DB().Get(&payload, `SELECT payload FROM platform_email WHERE to_email = ? AND template = 'join_code'
ORDER BY id DESC LIMIT 1`, to); err != nil {
		j.t.Fatalf("no join_code letter to %s: %v", to, err)
	}
	var p struct{ Code, Link string }
	if err := json.Unmarshal(payload, &p); err != nil || p.Code == "" {
		j.t.Fatalf("join_code letter without a code (%v)", err)
	}
	// The code alone: a link to the team's /join opens without the shared link's key («link expired»).
	if p.Link != "" {
		j.t.Fatalf("join_code letter carries a link %q, want the code alone", p.Link)
	}
	return p.Code
}

func (j *joinTeam) setLink(on bool) {
	j.t.Helper()
	if _, err := j.st.SetJoinLinkEnabled(context.Background(), platformstore.JoinLinkChange{
		TeamID: j.teamID, Actor: platformstore.Actor{UserID: j.ownerID}, IP: "10.6.0.1", Now: time.Now(),
	}, on); err != nil {
		j.t.Fatal(err)
	}
}

// A switched-off link is an unknown link on every step of the sign-up path: a join sign-up with it
// answers link_invalid and writes no account; a sign-up made while it was on gets no new code
// after it is turned off, and its code no longer confirms (link_invalid, no membership, no
// request). Turning the link on again does not revive that sign-up: it belongs to the old link.
func TestJoinLinkOffRefusesSignUpPath(t *testing.T) {
	j := newJoinTeam(t, "off-signup")
	ctx := tenant.With(ctxFrom("10.9.4.1", ""), tenant.Team{ID: j.teamID, Slug: "off-signup"})
	const pw = "join-password-1"
	signUp := func(email, link string) error {
		_, err := j.svc.SignUp(ctx, &auth.SignUpRequest{Email: email, Password: pw, Name: "Off Person", TermsAccepted: true, JoinLink: link})
		return err
	}
	isInvalid := func(err error) bool {
		return status.Code(err) == codes.NotFound && status.Convert(err).Message() == "link_invalid"
	}
	letters := func(email string) int {
		return j.count(`SELECT COUNT(*) FROM platform_email WHERE to_email = ? AND template = 'join_code'`, email)
	}

	// Never turned on: the default for every team.
	const never = "delivered+offnever@resend.dev"
	if err := signUp(never, "any-link"); !isInvalid(err) {
		t.Fatalf("join sign-up on a team whose link was never on = %v", err)
	}

	link := j.joinLink()
	const early = "delivered+offearly@resend.dev"
	if err := signUp(early, link); err != nil {
		t.Fatalf("join sign-up while on = %v", err)
	}
	code := j.joinCode(early)
	if letters(early) != 1 {
		t.Fatalf("join sign-up while on sent %d letters", letters(early))
	}

	j.setLink(false)
	const late = "delivered+offlate@resend.dev"
	if err := signUp(late, link); !isInvalid(err) {
		t.Fatalf("join sign-up with a switched-off link = %v", err)
	}
	if n := j.count(`SELECT COUNT(*) FROM platform_user WHERE email IN (?, ?)`, never, late); n != 0 {
		t.Fatalf("refused join sign-ups wrote %d accounts", n)
	}
	if _, err := j.svc.ResendVerification(ctx, &auth.ResendVerificationRequest{Email: early}); err != nil {
		t.Fatalf("resend while off = %v", err)
	}
	if letters(early) != 1 {
		t.Fatalf("resend while off sent a join code (%d letters)", letters(early))
	}
	if _, err := j.svc.ConfirmJoinCode(ctx, &auth.ConfirmJoinCodeRequest{Email: early, Code: code, Password: pw}); !isInvalid(err) {
		t.Fatalf("confirm join code while off = %v", err)
	}
	joined := func() int {
		return j.count(`SELECT COUNT(*) FROM team_member m JOIN platform_user u ON u.id = m.user_id
WHERE m.team_id = ? AND u.email = ?`, j.teamID, early)
	}
	asked := func() int {
		return j.count(`SELECT COUNT(*) FROM team_join_request r JOIN platform_user u ON u.id = r.user_id
WHERE r.team_id = ? AND u.email = ?`, j.teamID, early)
	}
	if joined() != 0 || asked() != 0 {
		t.Fatalf("confirm while off: %d memberships, %d requests", joined(), asked())
	}

	j.setLink(true)
	if _, err := j.svc.ConfirmJoinCode(ctx, &auth.ConfirmJoinCodeRequest{Email: early, Code: code, Password: pw}); !isInvalid(err) {
		t.Fatalf("confirm after the link came back with a new generation = %v", err)
	}
	if joined() != 0 || asked() != 0 {
		t.Fatalf("confirm after on again: %d memberships, %d requests", joined(), asked())
	}
}
