package tenant

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/grpc/metadata"
)

// slugPattern: 3–40 chars, lowercase latin letters, digits and inner hyphens.
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

var (
	errSlugShape    = errors.New("address must be 3-40 latin letters, digits or hyphens, starting and ending with a letter or digit")
	errSlugHyphens  = errors.New("address must not contain two hyphens in a row")
	errSlugReserved = errors.New("address is reserved")
)

var reservedSlugs = []string{
	"about",
	"account",
	"accounts",
	"admin",
	"api",
	"app",
	"assets",
	"auth",
	"backend",
	"beta",
	"billing",
	"blog",
	"bounce",
	"careers",
	"cdn",
	"changelog",
	"confirm",
	"console",
	"contact",
	"dev",
	"docs",
	"download",
	"enterprise",
	"features",
	"files",
	"grbpwr",
	"help",
	"home",
	"imap",
	"integrations",
	"invite",
	"join",
	"legal",
	"lekalo",
	"login",
	"logout",
	"mail",
	"media-proxy",
	"new",
	"oauth",
	"our-story",
	"overview",
	"partners",
	"press",
	"pricing",
	"privacy",
	"profile",
	"public",
	"register",
	"resend",
	"reset",
	"restore",
	"robots",
	"rsend",
	"security",
	"send",
	"settings",
	"shop",
	"signin",
	"signout",
	"signup",
	"sitemap",
	"smtp",
	"src",
	"sso",
	"staging",
	"static",
	"status",
	"support",
	"team",
	"teams",
	"terms",
	"ui-kit",
	"unsubscribe",
	"verify",
	"vpn",
	"welcome",
	"well-known",
	"workspace",
	"workspaces",
	"www",
	"zoho",
}

// ReservedSlugs returns the sorted names the platform keeps for itself. The returned slice is a copy.
func ReservedSlugs() []string { return slices.Clone(reservedSlugs) }

// IsReservedSlug reports whether s is in ReservedSlugs.
func IsReservedSlug(s string) bool {
	_, ok := slices.BinarySearch(reservedSlugs, s)
	return ok
}

// SlugShaped reports whether s has the workspace slug grammar, without applying registration's
// reserved-name policy. Addressing existing workspaces must use this shape check: grbpwr is both a
// reserved registration name and a real workspace.
func SlugShaped(s string) bool {
	return slugPattern.MatchString(s) && !strings.Contains(s, "--")
}

// ValidSlug checks a workspace address: shape, no "--", not reserved. Uniqueness against team and
// team_slug_history is the control plane's job. Team #1's own slug "grbpwr" is reserved on purpose:
// nobody can register it; team #1 holds it from EnsureTeamOne.
func ValidSlug(s string) error {
	if !slugPattern.MatchString(s) {
		return errSlugShape
	}
	if strings.Contains(s, "--") {
		return errSlugHyphens
	}
	if IsReservedSlug(s) {
		return errSlugReserved
	}
	return nil
}

// headerTeam is the gRPC metadata key of the Grpc-Metadata-X-Team header.
const headerTeam = "x-team"

// HeaderSlug returns the team slug the caller named in metadata x-team, lowercased and trimmed.
// "" means none: the call comes from the root host. It does not validate or resolve the slug.
func HeaderSlug(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(headerTeam)
	if len(vals) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(vals[0]))
}
