package platformauth

import (
	"net/url"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// ResetLetter is the «forgot password» letter (PurposeReset: one token with a link to the root
// site's /reset and a code, ResetTTL) for an owner's SendTeamMemberPasswordReset: the same letter
// RequestPasswordReset sends, built from the platform config the admin server holds. The member
// uses it like any reset letter (ResetPassword).
//
// teamSlug is where the member goes back after the new password is saved: the link becomes
// /reset#token=…&team=<slug> and the root site's reset page sends the member to that team's
// address instead of the root /login. Only the link carries it — the token row stays without a
// team (email_token.team_id is the sign-up path to an owner membership, never a reset's). An empty
// or malformed slug leaves the plain link.
func ResetLetter(cfg platformstore.Config, email, teamSlug, teamName string, now time.Time) platformstore.MakeLetter {
	s := &Service{pepper: cfg.TokenPepper, base: strings.ToLower(strings.Trim(strings.TrimSpace(cfg.BaseDomain), "./"))}
	mk := s.letter(PurposeReset, email, ResetTTL, now)
	back := ResetReturn(teamSlug)
	return func(userID int64, team *platformstore.TeamBrief) (platformstore.NewToken, platformstore.Letter, error) {
		tok, l, err := mk(userID, team)
		if err == nil && back != "" {
			l.Link += back
		}
		if err == nil {
			// The letter's «requested by <team>» line; the token itself still carries no team.
			l.TeamName = strings.TrimSpace(teamName)
		}
		return tok, l, err
	}
}

// ResetReturn is the fragment suffix that sends a reset back to a team's address ("&team=<slug>"),
// "" for an empty or malformed slug. Team #1's slug is reserved for registration, not here.
func ResetReturn(teamSlug string) string {
	if teamSlug == "" || (teamSlug != tenant.TeamOneSlug && tenant.ValidSlug(teamSlug) != nil) {
		return ""
	}
	return "&team=" + url.QueryEscape(teamSlug)
}

// errResetPasswordFirst is every refusal of platformstore.ErrResetPasswordFirst: a team owner set the
// account's password, so it joins, creates and links nothing outside that team until a reset by
// letter or code. Built per call (the gate counts package-level values).
func errResetPasswordFirst() error {
	return status.Error(codes.FailedPrecondition, "reset_password_first")
}
