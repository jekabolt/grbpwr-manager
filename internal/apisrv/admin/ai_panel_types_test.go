package admin

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
)

// The panel layer's boundary, read from the package's own types (a syntax check cannot see that
// s.x.reg.KeyFunc() is the registry). Production files only: tests wire the panel themselves.

const (
	registryPkg = "github.com/jekabolt/grbpwr-manager/internal/aiprov/registry"
	keyringPkg  = "github.com/jekabolt/grbpwr-manager/internal/aiprov/keyring"
	authPkg     = "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	panelFile   = "ai_panel.go"
)

var (
	adminPkgOnce sync.Once
	adminPkg     *packages.Package
	adminPkgErr  error
)

func loadAdminPkg(t *testing.T) *packages.Package {
	t.Helper()
	adminPkgOnce.Do(func() {
		pkgs, err := packages.Load(&packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedSyntax | packages.NeedTypes |
				packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
			Dir: ".",
		}, ".")
		if err != nil {
			adminPkgErr = err
			return
		}
		if len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
			adminPkgErr = packagesErr(pkgs)
			return
		}
		adminPkg = pkgs[0]
	})
	if adminPkgErr != nil {
		t.Fatal(adminPkgErr)
	}
	return adminPkg
}

func packagesErr(pkgs []*packages.Package) error {
	var errs []error
	for _, p := range pkgs {
		for _, e := range p.Errors {
			errs = append(errs, e)
		}
	}
	return fmt.Errorf("load the admin package: %w", errors.Join(errs...))
}

// named is the package path and name of t's named type, through one pointer.
func named(t types.Type) (pkg, name string) {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return "", ""
	}
	return n.Obj().Pkg().Path(), n.Obj().Name()
}

// keyHolder: a value or type that opens provider keys or switches providers — the registry, the key
// ring, and this package's panel wiring that carries both.
func keyHolder(t types.Type, self string) string {
	switch pkg, name := named(t); {
	case pkg == registryPkg && name == "Registry":
		return "*registry.Registry"
	case pkg == keyringPkg && name == "Ring":
		return "*keyring.Ring"
	case pkg == self && name == "AIProvidersWiring":
		return "AIProvidersWiring"
	}
	return ""
}

// The key-reading methods: never called in this package, ai_panel.go included. The designer tools'
// clients read their keys through closures app.go builds (registry.KeyFunc), not through here.
var keyReaders = map[string]map[string]bool{
	registryPkg: {"KeyFunc": true, "OpenRouterImagesKeyFunc": true, "AdminKey": true},
	keyringPkg:  {"Open": true},
}

// Outside ai_panel.go no field, parameter, variable, call or expression of the registry's, the
// ring's or the wiring's type, no read of the panel's fields or of Server.aiWired (its one
// declaration in server.go aside); nowhere a key read.
func TestAIRegistryOnlyBehindThePanel(t *testing.T) {
	p := loadAdminPkg(t)
	self := p.Types.Path()
	panelFields := map[types.Object]bool{}
	for _, n := range []string{"aiPanel", "AIProvidersWiring"} {
		st := p.Types.Scope().Lookup(n).Type().Underlying().(*types.Struct)
		for i := 0; i < st.NumFields(); i++ {
			panelFields[st.Field(i)] = true
		}
	}
	var aiWired types.Object
	srv := p.Types.Scope().Lookup("Server").Type().Underlying().(*types.Struct)
	for i := 0; i < srv.NumFields(); i++ {
		if srv.Field(i).Name() == "aiWired" {
			aiWired = srv.Field(i)
		}
	}
	if aiWired == nil {
		t.Fatal("Server has no aiWired field")
	}
	inPanel := func(pos token.Pos) bool { return filepath.Base(p.Fset.Position(pos).Filename) == panelFile }
	where := func(pos token.Pos) string {
		ps := p.Fset.Position(pos)
		return filepath.Base(ps.Filename) + ":" + strconv.Itoa(ps.Line)
	}

	for expr, tv := range p.TypesInfo.Types {
		if inPanel(expr.Pos()) {
			continue
		}
		if what := keyHolder(tv.Type, self); what != "" {
			// The one exception: Server's own field declaration `aiWired AIProvidersWiring`.
			if what == "AIProvidersWiring" && tv.IsType() && isAIWiredDecl(p, expr, aiWired) {
				continue
			}
			t.Errorf("%s: %s outside the panel layer", where(expr.Pos()), what)
		}
	}
	for id, obj := range p.TypesInfo.Uses {
		if inPanel(id.Pos()) {
			continue
		}
		if panelFields[obj] {
			t.Errorf("%s: reads the panel's field %s outside the panel layer", where(id.Pos()), obj.Name())
		}
		if obj == aiWired {
			t.Errorf("%s: reads Server.aiWired outside the panel layer", where(id.Pos()))
		}
	}
	// By what it can do, not by its name: no field, variable or parameter outside the panel whose
	// type (or its pointer) has a KeyFunc or an AdminKey method, a local interface included.
	for id, obj := range p.TypesInfo.Defs {
		v, ok := obj.(*types.Var)
		if !ok || inPanel(id.Pos()) {
			continue
		}
		if m := opensKeys(v.Type()); m != "" {
			t.Errorf("%s: %s has a %s method outside the panel layer", where(id.Pos()), v.Name(), m)
		}
	}
	for sel, s := range p.TypesInfo.Selections {
		f, ok := s.Obj().(*types.Func)
		if !ok || f.Pkg() == nil {
			continue
		}
		if keyReaders[f.Pkg().Path()][f.Name()] {
			t.Errorf("%s: calls %s.%s — a key read", where(sel.Pos()), f.Pkg().Name(), f.Name())
		}
	}
}

// opensKeys names the key-opening method (KeyFunc, AdminKey) in t's method set or *t's, "" if none.
func opensKeys(t types.Type) string {
	sets := []*types.MethodSet{types.NewMethodSet(t)}
	if _, isPtr := t.(*types.Pointer); !isPtr && !types.IsInterface(t) {
		sets = append(sets, types.NewMethodSet(types.NewPointer(t)))
	}
	for _, ms := range sets {
		for _, m := range []string{"KeyFunc", "AdminKey"} {
			for i := 0; i < ms.Len(); i++ {
				if ms.At(i).Obj().Name() == m {
					return m
				}
			}
		}
	}
	return ""
}

func isAIWiredDecl(p *packages.Package, typeExpr ast.Expr, aiWired types.Object) bool {
	for _, f := range p.Syntax {
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			if fld, ok := n.(*ast.Field); ok && fld.Type == typeExpr {
				for _, nm := range fld.Names {
					if p.TypesInfo.Defs[nm] == aiWired {
						found = true
					}
				}
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// Inside ai_panel.go: every method of aiPanel, exported or not, takes (ctx, authsrv.ProviderAdmin,
// …) and its first statement is literally `if err := <proof>.Check(); err != nil { return …, err }`.
// *Server's methods there are only the constructor and the wiring setter, whose body is exactly
// `s.aiWired = w`. A free function there touches none
// of the panel, the wiring, the registry, the ring, the store or the Server.
func TestAIPanelEveryMethodChecksFirst(t *testing.T) {
	p := loadAdminPkg(t)
	self := p.Types.Path()
	var file *ast.File
	for i, f := range p.CompiledGoFiles {
		if filepath.Base(f) == panelFile {
			file = p.Syntax[i]
		}
	}
	if file == nil {
		t.Fatal("no ai_panel.go in the package")
	}
	serverMethods := map[string]bool{"aiPanel": true, "SetAIProviders": true}
	methods := 0
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		pos := p.Fset.Position(fd.Pos()).String()
		if fd.Recv == nil {
			ast.Inspect(fd, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				tv, ok := p.TypesInfo.Types[e]
				if !ok {
					return true
				}
				pkg, name := named(tv.Type)
				if keyHolder(tv.Type, self) != "" || (pkg == self && (name == "aiPanel" || name == "Server")) ||
					(pkg == "github.com/jekabolt/grbpwr-manager/internal/dependency" && name == "AI") {
					t.Errorf("%s: free function %s touches %s.%s", pos, fd.Name.Name, pkg, name)
				}
				return true
			})
			continue
		}
		_, recv := named(p.TypesInfo.TypeOf(fd.Recv.List[0].Type))
		switch recv {
		case "Server":
			if !serverMethods[fd.Name.Name] {
				t.Errorf("%s: (*Server).%s in ai_panel.go: only the constructor and the setter live here", pos, fd.Name.Name)
			}
			if fd.Name.Name == "SetAIProviders" && !onlyStoresTheWiring(p, fd) {
				t.Errorf("%s: SetAIProviders must be exactly `s.aiWired = w`: nothing else leaves the wiring", pos)
			}
			continue
		case "aiPanel":
		default:
			t.Errorf("%s: method on %s in ai_panel.go", pos, recv)
			continue
		}
		methods++
		sig := p.TypesInfo.Defs[fd.Name].Type().(*types.Signature)
		params := sig.Params()
		if params.Len() < 2 {
			t.Errorf("%s: aiPanel.%s takes no proof", pos, fd.Name.Name)
			continue
		}
		if pkg, name := named(params.At(0).Type()); pkg != "context" || name != "Context" {
			t.Errorf("%s: aiPanel.%s: the first parameter is not a context", pos, fd.Name.Name)
		}
		proof := params.At(1)
		if pkg, name := named(proof.Type()); pkg != authPkg || name != "ProviderAdmin" {
			t.Errorf("%s: aiPanel.%s: the second parameter is not authsrv.ProviderAdmin", pos, fd.Name.Name)
			continue
		}
		if !checksFirst(p, fd, proof) {
			t.Errorf("%s: aiPanel.%s does not start with `if err := %s.Check(); err != nil { return … }`",
				pos, fd.Name.Name, proof.Name())
		}
	}
	if methods == 0 {
		t.Fatal("aiPanel has no methods")
	}
}

func checksFirst(p *packages.Package, fd *ast.FuncDecl, proof *types.Var) bool {
	if fd.Body == nil || len(fd.Body.List) == 0 {
		return false
	}
	is, ok := fd.Body.List[0].(*ast.IfStmt)
	if !ok || is.Init == nil || is.Else != nil || len(is.Body.List) == 0 {
		return false
	}
	as, ok := is.Init.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || as.Tok != token.DEFINE {
		return false
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Check" {
		return false
	}
	recv, ok := sel.X.(*ast.Ident)
	if !ok || p.TypesInfo.Uses[recv] != types.Object(proof) {
		return false
	}
	errVar := p.TypesInfo.Defs[as.Lhs[0].(*ast.Ident)]
	cond, ok := is.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ {
		return false
	}
	if x, ok := cond.X.(*ast.Ident); !ok || p.TypesInfo.Uses[x] != errVar {
		return false
	}
	if y, ok := cond.Y.(*ast.Ident); !ok || y.Name != "nil" || p.TypesInfo.Uses[y] != types.Universe.Lookup("nil") {
		return false
	}
	ret, ok := is.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	last, ok := ret.Results[len(ret.Results)-1].(*ast.Ident)
	return ok && p.TypesInfo.Uses[last] == errVar
}

// onlyStoresTheWiring: the body is the one statement `<recv>.aiWired = <param>`, the receiver's field
// and the setter's own parameter, nothing computed.
func onlyStoresTheWiring(p *packages.Package, fd *ast.FuncDecl) bool {
	if fd.Body == nil || len(fd.Body.List) != 1 || len(fd.Recv.List[0].Names) != 1 || len(fd.Type.Params.List) != 1 ||
		len(fd.Type.Params.List[0].Names) != 1 {
		return false
	}
	as, ok := fd.Body.List[0].(*ast.AssignStmt)
	if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return false
	}
	lhs, ok := as.Lhs[0].(*ast.SelectorExpr)
	if !ok || lhs.Sel.Name != "aiWired" {
		return false
	}
	recv, ok := lhs.X.(*ast.Ident)
	if !ok || p.TypesInfo.Uses[recv] != p.TypesInfo.Defs[fd.Recv.List[0].Names[0]] {
		return false
	}
	rhs, ok := as.Rhs[0].(*ast.Ident)
	return ok && p.TypesInfo.Uses[rhs] == p.TypesInfo.Defs[fd.Type.Params.List[0].Names[0]]
}
