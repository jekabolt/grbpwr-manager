// Package platformurl builds browser addresses on the platform domain.
package platformurl

import (
	"net/url"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/tenant"
)

// Style is the placement of a workspace slug in a platform address.
type Style uint8

const (
	// SubdomainStyle builds https://<slug>.<base>/<path>.
	SubdomainStyle Style = iota
	// PathStyle builds https://<base>/<slug>/<path>.
	PathStyle
)

// WorkspaceStyle is the one cutover switch for workspace addresses.
//
// Keep SubdomainStyle until the coordinated one-origin cutover.
var WorkspaceStyle = SubdomainStyle

// Path builds an absolute URL path from escaped path segments. Empty segments are omitted, so the
// result never contains a double slash. With no non-empty segments it returns "/".
func Path(segments ...string) string {
	var b strings.Builder
	for _, segment := range segments {
		if segment == "" {
			continue
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(segment))
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// Root builds an address on the platform's root host. Reference is a root-relative path with an
// optional query. Additional query values are appended safely; fragment is encoded as a fragment.
// It returns "" rather than emitting an address from an invalid base or reference.
func Root(base, reference string, query url.Values, fragment string) string {
	host, ok := validBase(base)
	if !ok {
		return ""
	}
	return build(host, "", reference, query, fragment)
}

// Workspace builds an address for an existing workspace. Reserved slugs such as the grandfathered
// grbpwr workspace remain addressable; the workspace slug must still match the platform slug grammar.
// It returns "" rather than emitting an address from an invalid base, slug, style or reference.
func Workspace(base, slug, reference string, query url.Values, fragment string) string {
	host, ok := validBase(base)
	if !ok || !validSlug(slug) {
		return ""
	}
	switch WorkspaceStyle {
	case SubdomainStyle:
		return buildSubdomain(slug+"."+host, reference, query, fragment)
	case PathStyle:
		return build(host, slug, reference, query, fragment)
	default:
		return ""
	}
}

// Storefront builds the platform-managed storefront address https://<slug>.shop.<base>/.... It is
// deliberately independent of WorkspaceStyle. Custom storefront domains keep their existing code.
func Storefront(base, slug, reference string, query url.Values, fragment string) string {
	host, ok := validBase(base)
	if !ok || !validSlug(slug) {
		return ""
	}
	return build(slug+".shop."+host, "", reference, query, fragment)
}

// buildSubdomain preserves the reference bytes used by the legacy workspace-host URLs. In
// particular, accepted Stripe return paths may contain dot segments, repeated slashes or a bare
// trailing question mark. The path-style builder below cleans the reference before prefixing it.
func buildSubdomain(host, reference string, query url.Values, fragment string) string {
	reference, ok := preservedReference(reference)
	if !ok {
		return ""
	}
	var b strings.Builder
	b.WriteString("https://")
	b.WriteString(host)
	b.WriteString(reference)
	if encoded := query.Encode(); encoded != "" {
		if strings.Contains(reference, "?") {
			b.WriteByte('&')
		} else {
			b.WriteByte('?')
		}
		b.WriteString(encoded)
	}
	if fragment != "" {
		var u url.URL
		setFragment(&u, fragment)
		b.WriteString(u.String())
	}
	return b.String()
}

func preservedReference(reference string) (string, bool) {
	if reference == "" {
		reference = "/"
	}
	if strings.HasPrefix(reference, "//") || strings.ContainsAny(reference, "\\\r\n\t #") ||
		strings.Contains(reference, "://") {
		return "", false
	}
	if !strings.HasPrefix(reference, "/") {
		reference = "/" + reference
	}
	return reference, true
}

func build(host, prefix, reference string, query url.Values, fragment string) string {
	escapedPath, rawQuery, ok := cleanReference(reference)
	if !ok {
		return ""
	}
	if prefix != "" {
		if escapedPath == "/" {
			escapedPath = Path(prefix) + "/"
		} else {
			escapedPath = Path(prefix) + escapedPath
		}
	}
	if encoded := query.Encode(); encoded != "" {
		if rawQuery != "" {
			rawQuery += "&"
		}
		rawQuery += encoded
	}
	path, err := url.PathUnescape(escapedPath)
	if err != nil {
		return ""
	}
	u := url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     path,
		RawPath:  escapedPath,
		RawQuery: rawQuery,
	}
	setFragment(&u, fragment)
	return u.String()
}

func setFragment(u *url.URL, fragment string) {
	// Callers that build key/value fragments use url.Values.Encode, matching the old emitted
	// addresses. RawFragment preserves that valid escaping; for an unescaped fragment (for example
	// "row 1"), URL.String ignores an invalid RawFragment and safely escapes Fragment itself.
	if decoded, err := url.PathUnescape(fragment); err == nil {
		u.Fragment, u.RawFragment = decoded, fragment
	} else {
		u.Fragment = fragment
	}
}

func cleanReference(reference string) (path, rawQuery string, ok bool) {
	if reference == "" {
		reference = "/"
	}
	u, err := url.Parse(reference)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Fragment != "" {
		return "", "", false
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", "", false
	}
	escaped := u.EscapedPath()
	if escaped == "" {
		escaped = "/"
	}
	if !strings.HasPrefix(escaped, "/") {
		escaped = "/" + escaped
	}
	trailing := strings.HasSuffix(escaped, "/")
	segments := strings.Split(escaped, "/")
	clean := make([]string, 0, len(segments))
	for _, raw := range segments {
		if raw == "" {
			continue
		}
		segment, err := url.PathUnescape(raw)
		if err != nil || segment == "." || segment == ".." {
			return "", "", false
		}
		clean = append(clean, url.PathEscape(segment))
	}
	path = "/" + strings.Join(clean, "/")
	if trailing && len(clean) > 0 {
		path += "/"
	}
	return path, u.RawQuery, true
}

func validBase(raw string) (string, bool) {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "/:@?#[]") {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if !validDNSLabel(label) {
			return "", false
		}
	}
	return host, true
}

func validDNSLabel(label string) bool {
	if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func validSlug(slug string) bool {
	return tenant.SlugShaped(slug)
}
