package platformurl

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWorkspaceURLs(t *testing.T) {
	original := WorkspaceStyle
	t.Cleanup(func() { WorkspaceStyle = original })

	tests := []struct {
		name      string
		style     Style
		slug      string
		reference string
		query     url.Values
		fragment  string
		want      string
	}{
		{"subdomain root", SubdomainStyle, "grbpwr", "/", nil, "", "https://grbpwr.lekalo.studio/"},
		{"subdomain path", SubdomainStyle, "acme", Path("tasks"), nil, "", "https://acme.lekalo.studio/tasks"},
		{"path root", PathStyle, "grbpwr", "/", nil, "", "https://lekalo.studio/grbpwr/"},
		{"path route", PathStyle, "acme", Path("tasks"), nil, "", "https://lekalo.studio/acme/tasks"},
		{"query and fragment", PathStyle, "acme", Path("tasks", "DES/1"), url.Values{"view": {"mine & yours"}}, "row 1",
			"https://lekalo.studio/acme/tasks/DES%2F1?view=mine+%26+yours#row%201"},
		{"google link return", PathStyle, "grbpwr", Path("me"), url.Values{"google": {"linked"}}, "",
			"https://lekalo.studio/grbpwr/me?google=linked"},
		{"existing query", PathStyle, "acme", "/shop?tab=pay", url.Values{"stripe": {"finish"}}, "token=x",
			"https://lekalo.studio/acme/shop?tab=pay&stripe=finish#token=x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			WorkspaceStyle = tt.style
			if got := Workspace("Lekalo.Studio.", tt.slug, tt.reference, tt.query, tt.fragment); got != tt.want {
				t.Fatalf("Workspace() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkspaceSubdomainStylePreservesLegacyReference(t *testing.T) {
	original := WorkspaceStyle
	t.Cleanup(func() { WorkspaceStyle = original })
	WorkspaceStyle = SubdomainStyle

	tests := []struct {
		name      string
		reference string
		query     url.Values
		fragment  string
		want      string
	}{
		{"ordinary path", "/shop", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop?stripe=finish"},
		{"dot segment", "/shop/../settings", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop/../settings?stripe=finish"},
		{"double slash", "/shop//settings", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop//settings?stripe=finish"},
		{"trailing question mark", "/shop?", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop?&stripe=finish"},
		{"existing query", "/shop?tab=pay", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop?tab=pay&stripe=finish"},
		{"bad query escape", "/shop?tab=%zz", url.Values{"stripe": {"finish"}}, "", "https://acme.lekalo.studio/shop?tab=%zz&stripe=finish"},
		{"fragment", "/shop", url.Values{"stripe": {"finish"}}, "token=x", "https://acme.lekalo.studio/shop?stripe=finish#token=x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Workspace("lekalo.studio", "acme", tt.reference, tt.query, tt.fragment); got != tt.want {
				t.Fatalf("Workspace() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRootAndStorefrontURLs(t *testing.T) {
	original := WorkspaceStyle
	t.Cleanup(func() { WorkspaceStyle = original })
	if got := Root("Beta.Lekalo.Studio.", Path("auth", "oauth"), nil, "code=x y"); got != "https://beta.lekalo.studio/auth/oauth#code=x%20y" {
		t.Fatalf("Root() = %q", got)
	}
	fragment := url.Values{"email": {"person+tag@example.test"}}.Encode()
	if got := Root("beta.lekalo.studio", Path("reset"), nil, fragment); got != "https://beta.lekalo.studio/reset#email=person%2Btag%40example.test" {
		t.Fatalf("encoded fragment = %q", got)
	}
	for _, style := range []Style{SubdomainStyle, PathStyle} {
		WorkspaceStyle = style
		if got := Storefront("beta.lekalo.studio", "grbpwr", Path("products", "coat"), nil, ""); got != "https://grbpwr.shop.beta.lekalo.studio/products/coat" {
			t.Errorf("style %d storefront = %q", style, got)
		}
	}
}

func TestInvalidInputEmitsNoURL(t *testing.T) {
	original := WorkspaceStyle
	t.Cleanup(func() { WorkspaceStyle = original })
	WorkspaceStyle = PathStyle
	for _, tc := range []struct {
		name, base, slug, reference string
	}{
		{"host path", "lekalo.studio/evil", "acme", "/tasks"},
		{"host credentials", "good.test@evil.test", "acme", "/tasks"},
		{"slug host", "lekalo.studio", "acme.evil", "/tasks"},
		{"slug traversal", "lekalo.studio", "../evil", "/tasks"},
		{"short slug", "lekalo.studio", "ab", "/tasks"},
		{"absolute reference", "lekalo.studio", "acme", "https://evil.test/tasks"},
		{"network reference", "lekalo.studio", "acme", "//evil.test/tasks"},
		{"fragment in reference", "lekalo.studio", "acme", "/tasks#unsafe"},
		{"dot segment", "lekalo.studio", "acme", "/tasks/../admin"},
		{"bad query", "lekalo.studio", "acme", "/tasks?x=%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Workspace(tc.base, tc.slug, tc.reference, nil, ""); got != "" {
				t.Fatalf("Workspace() emitted %q", got)
			}
		})
	}
	WorkspaceStyle = Style(99)
	if got := Workspace("lekalo.studio", "acme", "/tasks", nil, ""); got != "" {
		t.Fatalf("unknown style emitted %q", got)
	}
}

// TestWorkspaceHostsHaveOneBuilder is a best-effort source guard for the concatenation forms this
// migration removed: a non-test Go expression containing a slug, the separating ".", and either
// "https://" or a base expression. tenantbind/binder.go is the documented exception: it compares an
// Origin with the legacy workspace host and does not emit an address. Storefront hosts are
// intentionally separate.
func TestWorkspaceHostsHaveOneBuilder(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	fset := token.NewFileSet()
	var violations []string
	err := fs.WalkDir(os.DirFS(root), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == ".git" || path == "vendor" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "internal/platformurl/") || path == "internal/tenantbind/binder.go" {
			return nil
		}
		file, err := parser.ParseFile(fset, filepath.Join(root, path), nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			expr, ok := node.(*ast.BinaryExpr)
			if !ok || expr.Op != token.ADD {
				return true
			}
			if handwrittenWorkspaceHost(expr) {
				pos := fset.Position(expr.Pos())
				violations = append(violations, path+":"+strconv.Itoa(pos.Line))
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("workspace hosts built outside platformurl: %s", strings.Join(violations, ", "))
	}
}

func handwrittenWorkspaceHost(expr ast.Expr) bool {
	var hasHTTPS, hasDot, hasSlug, hasBase bool
	ast.Inspect(expr, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BasicLit:
			if n.Kind != token.STRING {
				break
			}
			value, err := strconv.Unquote(n.Value)
			if err != nil {
				break
			}
			hasHTTPS = hasHTTPS || value == "https://"
			hasDot = hasDot || value == "."
		case *ast.Ident:
			hasSlug = hasSlug || strings.EqualFold(n.Name, "slug")
			hasBase = hasBase || strings.EqualFold(n.Name, "base") || strings.EqualFold(n.Name, "baseDomain")
		}
		return true
	})
	return (hasHTTPS || hasBase) && hasDot && hasSlug
}
