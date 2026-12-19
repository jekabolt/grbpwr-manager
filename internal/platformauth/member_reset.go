package platformauth

import (
	"strings"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/platformstore"
)

// ResetLetter is the «forgot password» letter (PurposeReset: one token with a link to the root
// site's /reset and a code, ResetTTL) for an owner's SendTeamMemberPasswordReset: the same letter
// RequestPasswordReset sends, built from the platform config the admin server holds. The member
// uses it like any reset letter (ResetPassword).
func ResetLetter(cfg platformstore.Config, email string, now time.Time) platformstore.MakeLetter {
	s := &Service{pepper: cfg.TokenPepper, base: strings.ToLower(strings.Trim(strings.TrimSpace(cfg.BaseDomain), "./"))}
	return s.letter(PurposeReset, email, ResetTTL, now)
}
