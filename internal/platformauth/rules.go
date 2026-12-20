package platformauth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
)

// Lifetimes (02-DESIGN §4, §5, §8).
const (
	VerifyTTL      = 24 * time.Hour
	ResetTTL       = time.Hour // at least platformstore.ResetLetterWindow, the letters' cap window
	RestoreTTL     = time.Hour // a restore letter (RequestAccountRestore, a sign-up with a deleted account's email)
	HandoffTTL     = 60 * time.Second
	HandoffLongTTL = 10 * time.Minute // issued by VerifyEmail / AcceptInvite
	// RootSessionTTL is the root session's absolute lifetime from sign-in (password or provider); it
	// is never renewed (teams O §5).
	RootSessionTTL = 30 * 24 * time.Hour
	// SignInCodeTTL is the provider sign-in code's lifetime (single use, hashed).
	SignInCodeTTL = 60 * time.Second
	// BridgeRootTTL caps a root session opened from a team session (IssueRootSignInCode); it also
	// never outlives the device it came from (bridge.go).
	BridgeRootTTL     = time.Hour
	PendingTeamTTL    = 48 * time.Hour
	InviteLetterTTL   = 7 * 24 * time.Hour
	CodeFailureWindow = 24 * time.Hour
)

// Caps (02-DESIGN §5, §8).
const (
	MaxUserCodeFailures  = 10 // wrong codes per account and trusted source before that source locks
	MaxCodeTriesPerIPHr  = 30
	MaxLettersPerEmailHr = 3
	// MaxOwnerResetLettersHr caps the reset letters a team owner sends a member's address
	// (SendTeamMemberPasswordReset), counted with the other reset letters to that address in the
	// hour (invites and the rest do not count): since the last password change, and twice it in
	// all (platformstore resetRoomTx). One place under MaxLettersPerEmailHr, on both counts,
	// always stays with the person's own «forgot password», which counts reset letters only too.
	MaxOwnerResetLettersHr = MaxLettersPerEmailHr - 1
	MaxSignUpsPerIPHr      = 5
	// MaxResetRequestsPerIPMin bounds the public, generic password-reset request path before its
	// timing-equalizing PBKDF2 check.
	MaxResetRequestsPerIPMin = 10
	// MaxJoinsPerIPHr bounds join-link sign-ups and JoinTeam per client IP: a studio office is one
	// address, so the join path has its own budget and never eats the workspace sign-up one.
	MaxJoinsPerIPHr = 30
	// MaxCreateTeamsPerHr bounds CreateTeam per account (abuse, not a product cap: own teams have
	// none, only the operator's approval limits them).
	MaxCreateTeamsPerHr = 5
	// MaxMyInviteAcceptsPerHr bounds AcceptMyInvite per account (each accept stages a team's row).
	MaxMyInviteAcceptsPerHr = 30
	// MaxLogoSetsPerHr bounds SetTeamLogo per account; MaxLogoDecodes bounds the logos decoded at
	// once across the process (memory).
	MaxLogoSetsPerHr = 30
	MaxLogoDecodes   = 2
	// MaxRootCodesPerHr bounds IssueRootSignInCode per account (one per `teams` click).
	MaxRootCodesPerHr = 60
	// Shared offices have a separate, larger budget for committed entries.
	MaxWorkspaceEntriesPerHr   = 60
	MaxWorkspaceEntriesPerIPHr = 600
	MaxWorkspaceAttemptsPerMin = 90
	workspaceRightsTimeout     = 5 * time.Second
	// PasswordFailureWindow / MaxPasswordFailures are the persistent password-guess budget for one
	// (login, trusted source) pair. The eleventh attempt is refused before a password check.
	PasswordFailureWindow = time.Minute
	MaxPasswordFailures   = 10
)

// AuthAttemptKey is the opaque database key of one attempt bucket. NUL separates inputs that
// accepted logins and canonical IP strings cannot contain.
func AuthAttemptKey(kind, account, source string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + strings.ToLower(strings.TrimSpace(account)) + "\x00" + source))
	return hex.EncodeToString(sum[:])
}

// Field limits.
const (
	MinPasswordLen = 8
	// MaxPasswordLen bounds the PBKDF2 input: a megabyte "password" costs the server, not the guesser.
	MaxPasswordLen = 256
	MaxTeamNameLen = 120
	maxEmailLen    = 254
	maxHandleLen   = 63
)

var (
	errNoSlug       = errors.New("platformauth: no free address found")
	errBadEmail     = errors.New("email is not valid")
	errBadPassword  = errors.New("password must be 8 or more characters")
	errLongPassword = errors.New("password is too long")
	errBadTeamName  = errors.New("team name must be 1-120 characters")
	errBadHandle    = errors.New("name must be 2-63 latin letters, digits, dots, dashes or underscores")
)

// handlePattern: what a person may choose as a handle (the join form's «name»).
var handlePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)

// NormalizeEmail lowercases and validates an ASCII address; only a bare local@domain is accepted.
// Internationalised domains must be supplied in their ASCII (punycode) form. Keeping identity
// input byte-exact also prevents a database collation from equating different mailboxes.
func NormalizeEmail(s string) (string, error) {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return "", errBadEmail
		}
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > maxEmailLen {
		return "", errBadEmail
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" {
		return "", errBadEmail
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || !strings.Contains(s[at+1:], ".") {
		return "", errBadEmail
	}
	return s, nil
}

// CheckPassword applies the sheet's rule: 8 or more characters (runes), at most MaxPasswordLen bytes.
func CheckPassword(p string) error {
	if len(p) > MaxPasswordLen {
		return errLongPassword
	}
	if utf8.RuneCountInString(p) < MinPasswordLen {
		return errBadPassword
	}
	return nil
}

// invisibleIdentityRune rejects formatting characters that can make two visible identities look
// alike or reorder their display. Keep the ranges explicit: rejecting every Unicode format rune
// would also reject legitimate script shaping characters.
func invisibleIdentityRune(r rune) bool {
	return unicode.IsControl(r) ||
		(r >= '\u200b' && r <= '\u200f') ||
		(r >= '\u202a' && r <= '\u202e') ||
		(r >= '\u2066' && r <= '\u2069') ||
		r == '\ufeff'
}

// CleanTeamName trims a team name, collapses inner runs of spaces and checks it: 1–120 runes, any
// script, and no control or identity-obscuring formatting characters.
func CleanTeamName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", errBadTeamName
	}
	n := utf8.RuneCountInString(s)
	if n < 1 || n > MaxTeamNameLen {
		return "", errBadTeamName
	}
	for _, r := range s {
		if invisibleIdentityRune(r) || r == '\u2028' || r == '\u2029' {
			return "", errBadTeamName
		}
	}
	return strings.Join(strings.Fields(s), " "), nil
}

// CheckHandle validates a handle a person chose.
func CheckHandle(h string) error {
	if !handlePattern.MatchString(h) || entity.AIActorIsReserved(h) {
		return errBadHandle
	}
	return nil
}

// HandleBase derives a handle from an email's local part: lowercase, only [a-z0-9._-], starting
// with a letter or digit, 2–63 characters; "user" when nothing usable is left or the result is a
// reserved name (system, unknown, the operator actor).
func HandleBase(email string) string {
	local := email
	if at := strings.LastIndexByte(email, '@'); at >= 0 {
		local = email[:at]
	}
	if plus := strings.IndexByte(local, '+'); plus > 0 {
		local = local[:plus]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(local) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	h := strings.TrimLeft(b.String(), "._-")
	if len(h) > maxHandleLen-4 { // room for "-NNN"
		h = h[:maxHandleLen-4]
	}
	if CheckHandle(h) != nil {
		return "user"
	}
	return h
}

// HandleCandidate is the n-th candidate for a base: base, base-2, base-3 …
func HandleCandidate(base string, n int) string {
	if n <= 1 {
		return base
	}
	return base + "-" + itoa(n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// ParseOperatorEmails reads PLATFORM_OPERATOR_EMAILS: a comma-separated list, trimmed, empties
// dropped, lowercased, deduplicated, invalid addresses dropped (returned apart so boot can log them).
func ParseOperatorEmails(s string) (emails, invalid []string) {
	seen := map[string]bool{}
	for p := range strings.SplitSeq(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		e, err := NormalizeEmail(p)
		if err != nil {
			invalid = append(invalid, p)
			continue
		}
		if !seen[e] {
			seen[e] = true
			emails = append(emails, e)
		}
	}
	return emails, invalid
}
