package admin

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/rbac"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// teamOwnerCtx is what a team chain hands a handler: team #1's owner, signed in, super — and no
// panel proof, which no team chain makes.
func teamOwnerCtx() context.Context {
	return authsrv.PutAdminUsername(context.Background(), "team-one-owner")
}

func wantPanelRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if st, _ := status.FromError(err); err == nil || st.Code() != codes.PermissionDenied || st.Message() != "console_only" {
		t.Errorf("%s: %v, want PermissionDenied console_only", what, err)
	}
}

// Every exported method of the panel layer takes (ctx, authsrv.ProviderAdmin, ...) and, called with
// a team's context and no proof, refuses before it touches the store (the store here is nil: a
// method that reached it would panic). A new method without the proof argument fails here.
func TestAIPanelLayerRefusesWithoutProof(t *testing.T) {
	typ := reflect.TypeOf(aiPanel{})
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	proofType := reflect.TypeOf(authsrv.ProviderAdmin{})
	errType := reflect.TypeOf((*error)(nil)).Elem()
	if typ.NumMethod() == 0 {
		t.Fatal("the panel layer has no exported methods")
	}
	for i := 0; i < typ.NumMethod(); i++ {
		m := typ.Method(i)
		ft := m.Type // receiver first
		if ft.NumIn() < 3 || ft.In(1) != ctxType || ft.In(2) != proofType {
			t.Errorf("%s: want (ctx, authsrv.ProviderAdmin, ...), got %s", m.Name, ft)
			continue
		}
		if ft.NumOut() == 0 || ft.Out(ft.NumOut()-1) != errType {
			t.Errorf("%s: the last result is not an error", m.Name)
			continue
		}
		args := []reflect.Value{reflect.ValueOf(aiPanel{}), reflect.ValueOf(teamOwnerCtx()), reflect.ValueOf(authsrv.ProviderAdmin{})}
		for j := 3; j < ft.NumIn(); j++ {
			args = append(args, reflect.Zero(ft.In(j)))
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: reached the store without a proof (%v)", m.Name, r)
				}
			}()
			out := m.Func.Call(args)
			err, _ := out[len(out)-1].Interface().(error)
			wantPanelRefusal(t, m.Name, err)
		}()
	}
}

// Every console-only AdminService method's handler refuses a team's context first: an empty server
// (no store, no registry) must never be reached.
func TestAIPanelHandlersRefuseATeam(t *testing.T) {
	srv := reflect.ValueOf(&Server{})
	n := 0
	for _, md := range pb_admin.AdminService_ServiceDesc.Methods {
		if !rbac.ConsoleOnly("/admin.AdminService/" + md.MethodName) {
			continue
		}
		n++
		h := srv.MethodByName(md.MethodName)
		if !h.IsValid() {
			t.Errorf("%s: no handler on *Server", md.MethodName)
			continue
		}
		req := reflect.New(h.Type().In(1).Elem())
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: ran past the proof check (%v)", md.MethodName, r)
				}
			}()
			out := h.Call([]reflect.Value{reflect.ValueOf(teamOwnerCtx()), req})
			err, _ := out[1].Interface().(error)
			wantPanelRefusal(t, md.MethodName, err)
		}()
	}
	if n == 0 {
		t.Fatal("no console-only method")
	}
}

// The store's AI() is reached in this package's code only through the panel layer (ai_panel.go):
// a handler that called it directly would skip the proof.
func TestAIStoreOnlyThroughThePanel(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "ai_panel.go" {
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
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "AI" {
				t.Errorf("%s: %s reaches the store's AI() outside the panel layer", fset.Position(sel.Pos()), exprString(sel.X))
			}
			return true
		})
	}
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	}
	return fmt.Sprintf("%T", e)
}
