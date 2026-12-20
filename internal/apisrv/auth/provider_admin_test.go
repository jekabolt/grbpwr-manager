package auth

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	authjwt "github.com/jekabolt/grbpwr-manager/internal/auth/jwt"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
)

// The AI panel's proof is made in exactly two places of this package's non-test code, both at the
// end of a chain: consoleAdminChain and adminChain (teams mode off). A ProviderAdmin literal is
// written only in its one constructor.
func TestProviderAdminMintedOnlyByTheChains(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var mints, literals []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "withProviderAdmin" {
						mints = append(mints, fn.Name.Name)
					}
				case *ast.CompositeLit:
					if id, ok := x.Type.(*ast.Ident); ok && id.Name == "ProviderAdmin" {
						literals = append(literals, fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	sort.Strings(mints)
	if strings.Join(mints, ",") != "WithProviderAdminForTest,adminChain,consoleAdminChain" {
		t.Errorf("withProviderAdmin is called from %v, want adminChain, consoleAdminChain (and the test helper)", mints)
	}
	if strings.Join(literals, ",") != "withProviderAdmin" {
		t.Errorf("a ProviderAdmin literal is written in %v, want withProviderAdmin alone", literals)
	}
}

// Teams mode: no team token ends its chain with the panel's proof, whatever the method and the role:
// a panel method that rbac filed under a team section by mistake would reach its handler with none,
// and the panel refuses. The console operator's chain carries it with the operator's handle.
func TestProviderAdminOnlyOnTheConsoleChain(t *testing.T) {
	srv := newEdgeServer(t, newEdge())
	teamOneOwner := teamToken(t, srv, authjwt.TeamClaims{TeamID: 1, Audience: authjwt.AudTeam, Super: true})
	passed := 0
	for _, m := range adminMethods() {
		if rbac.ConsoleOnly(m) {
			continue
		}
		ctx, err := callAdmin(srv, m, teamOneOwner, "https://grbpwr.lekalo.studio")
		if err != nil || ctx == nil {
			continue // the method is closed to this token for its own reason
		}
		passed++
		if _, err := ProviderAdminFrom(ctx); err == nil {
			t.Errorf("%s: team #1 owner's chain carries the AI panel's proof", m)
		}
	}
	if passed == 0 {
		t.Fatal("team #1 owner passed no team method: the check proved nothing")
	}

	srv.platform.cfg.OperatorSecondStep = "on"
	op := teamToken(t, srv, authjwt.TeamClaims{Handle: "im", Audience: authjwt.AudConsole, UserID: 42, SecondStep: true})
	for _, m := range consoleOnlyMethods {
		ctx, err := callAdmin(srv, m, op, "https://console.lekalo.studio")
		if err != nil {
			t.Fatalf("%s: operator refused: %v", m, err)
		}
		if p, err := ProviderAdminFrom(ctx); err != nil || p.Handle() != "im" {
			t.Errorf("%s: operator's proof %+v, %v", m, p, err)
		}
	}
}

// Teams mode off: the installation's super carries the proof, as it kept the panel before teams.
func TestProviderAdminModeOffSuper(t *testing.T) {
	srv := newEdgeServer(t, nil)
	for _, m := range consoleOnlyMethods {
		ctx, err := callAdmin(srv, m, legacyToken(t, srv), "")
		if err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		if _, err := ProviderAdminFrom(ctx); err != nil {
			t.Errorf("%s: mode-off super has no proof: %v", m, err)
		}
	}
	wantConsoleOnly(t, "zero proof", ProviderAdmin{}.Check())
}
