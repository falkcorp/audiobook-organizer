// file: internal/books/start_requests_test.go
// guid: 8e76b3ec-495f-46c2-b48a-db9ec447e087

package books

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// Every start the code states with a taskstart.Request literal names a kind
// that exists, and the route arm of a kind that has one. Both are plain strings
// at the call site, and both fail only at run time: a wrong kind answers 500,
// and a missing arm answers 403 to the people the route admits.
func TestStartRequests_NameRealKindsAndTheirRouteArm(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	known := map[string]bool{}
	for _, d := range defs {
		known[string(d.Kind())] = true
	}
	armOf := map[string]string{}
	for name, a := range routeArms {
		armOf[string(a.kind)] = name
	}

	type start struct{ pos, kind, route string }
	var starts []start
	consts := map[string]string{} // constant name -> its "books.…" value
	alias := map[string]string{}  // constant name -> the constant it is set to
	fset := token.NewFileSet()
	var files []*ast.File
	for _, root := range []string{"..", "../../cmd"} {
		require.NoError(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err == nil {
				files = append(files, f)
			}
			return err
		}))
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				return true
			}
			for i, v := range vs.Values {
				if c, ok := v.(*ast.CallExpr); ok && len(c.Args) == 1 {
					v = c.Args[0] // tasks.Kind("…")
				}
				switch v := v.(type) {
				case *ast.BasicLit:
					if s, ok := stringLit(v); ok && strings.HasPrefix(s, "books.") {
						consts[vs.Names[i].Name] = s
					}
				case *ast.Ident:
					alias[vs.Names[i].Name] = v.Name
				case *ast.SelectorExpr:
					alias[vs.Names[i].Name] = v.Sel.Name
				}
			}
			return true
		})
	}
	kindOf := func(name string) string {
		if k, ok := consts[name]; ok {
			return k
		}
		return consts[alias[name]]
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isTaskstartRequest(lit.Type) || len(lit.Elts) == 0 {
				return true
			}
			s := start{pos: fset.Position(lit.Pos()).String()}
			for _, e := range lit.Elts {
				kv := e.(*ast.KeyValueExpr)
				switch kv.Key.(*ast.Ident).Name {
				case "Kind":
					switch v := kv.Value.(type) {
					case *ast.BasicLit:
						s.kind, _ = stringLit(v)
					case *ast.Ident:
						s.kind = kindOf(v.Name)
					case *ast.SelectorExpr:
						s.kind = kindOf(v.Sel.Name)
					}
				case "Route":
					s.route, _ = stringLit(kv.Value)
				}
			}
			starts = append(starts, s)
			return true
		})
	}
	require.NotEmpty(t, starts)
	// The forward of HEAD's op registry computes its kind from the op's id.
	// maintenance_dispatcher.go builds the kind from the job id in the URL, after
	// looking the job up.
	computed := []string{"tasks_on_core.go", "maintenance_dispatcher.go"}
	for _, s := range starts {
		file := filepath.Base(strings.SplitN(s.pos, ":", 2)[0])
		if s.kind == "" {
			if !slices.Contains(computed, file) {
				t.Errorf("%s: the kind is neither a string nor a constant this test can read", s.pos)
			}
			continue
		}
		if !known[s.kind] {
			t.Errorf("%s starts %q, which no books task list defines", s.pos, s.kind)
		}
		if _, err := tasks.ParseKind(s.kind); err != nil {
			t.Errorf("%s: %v", s.pos, err)
		}
		if want := armOf[s.kind]; s.route != want && !slices.Contains(startsWithoutTheArm, s.kind+" "+file) {
			t.Errorf("%s starts %s with route %q, want %q", s.pos, s.kind, s.route, want)
		}
	}
}

// startsWithoutTheArm are starts of a kind that has a route arm which do not
// serve that route, as "kind file".
var startsWithoutTheArm = []string{}

func isTaskstartRequest(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Request" {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == "taskstart"
}

func stringLit(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(l.Value)
	return s, err == nil
}
