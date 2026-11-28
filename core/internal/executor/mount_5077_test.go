// file: core/internal/executor/mount_5077_test.go
// version: 1.0.0
// guid: 45d3b83f-832b-4cec-9c6e-cf6892ca5375
// last-edited: 2026-11-28

package executor

import (
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/falkcorp/mediacore/archtest/typedload"
)

// The mount condition (F5-18 reach review, S2): core's task routes (taskhttp)
// may be mounted only after #5077 removes mayCancel's own-run arm, because until
// then cancel and discard of an imported run are wider than HEAD for the run's
// own actor (widerUntil5077 lists the cells). The routes are built at P7 and
// held in kernelTasks.server, which nothing outside tests reads yet. The day
// non-test code in core reaches the route table of the *taskhttp.Server (its
// Handler or Routes, in any spelling) is the day the routes are live, and from
// then widerUntil5077 must answer false for every cell, which means it is
// deleted along with the arm.
//
// The scan is typed, not lexical. A scan for a selector named "server" saw one
// spelling of the read; it missed a method called through the local the P7
// build holds the server in, a method value, and a second build of the server
// anywhere in core. So the packages are type-checked and the questions are put
// to the type information: which methods of *taskhttp.Server hand out a route
// (derived from the type, not a list of two names), where any of them is
// referenced, where a field holding the server is read, and how many places
// build a server.

const (
	taskhttpPath = "github.com/falkcorp/mediacore/internal/taskhttp"
	// p7Build is the one file that may build the server (core's P7 step); it is
	// the scan's own proof that it looked: a scan that does not meet it ran over
	// nothing.
	p7Build = "kernel/tasks.go"
)

// mountUse is one place in non-test core code that makes the task routes
// reachable, or builds a server.
type mountUse struct {
	file string // slash path relative to the module root
	line int
	what string
}

func (u mountUse) String() string { return fmt.Sprintf("%s:%d %s", u.file, u.line, u.what) }

// isTaskhttpServer reports whether t is taskhttp.Server or a pointer to it.
func isTaskhttpServer(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	o := n.Origin().Obj()
	return o.Pkg() != nil && o.Pkg().Path() == taskhttpPath && o.Name() == "Server"
}

// exposesRoutes reports whether a value of type t hands its holder a route or
// the whole route table: it can serve HTTP (an http.Handler, a mux), or it is,
// or is built of, a type declared in taskhttp (a Route, a slice of them).
func exposesRoutes(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if obj, _, _ := types.LookupFieldOrMethod(t, true, nil, "ServeHTTP"); obj != nil {
		if _, ok := obj.(*types.Func); ok {
			return true
		}
	}
	switch u := types.Unalias(t).(type) {
	case *types.Pointer:
		return exposesRoutes(u.Elem(), seen)
	case *types.Slice:
		return exposesRoutes(u.Elem(), seen)
	case *types.Array:
		return exposesRoutes(u.Elem(), seen)
	case *types.Map:
		return exposesRoutes(u.Key(), seen) || exposesRoutes(u.Elem(), seen)
	case *types.Named:
		if o := u.Obj(); o.Pkg() != nil && o.Pkg().Path() == taskhttpPath {
			return true
		}
		return exposesRoutes(u.Underlying(), seen)
	case *types.Struct:
		for f := range u.Fields() {
			if exposesRoutes(f.Type(), seen) {
				return true
			}
		}
	}
	return false
}

// routeMethods returns the names of the exported methods of *taskhttp.Server
// that expose routes, read off the type: today Handler and Routes, and any
// method added later that returns a handler or a route list.
func routeMethods(server *types.Named) map[string]bool {
	out := map[string]bool{}
	ms := types.NewMethodSet(types.NewPointer(server))
	for m := range ms.Methods() {
		fn, ok := m.Obj().(*types.Func)
		if !ok || !fn.Exported() {
			continue
		}
		res := fn.Signature().Results()
		for r := range res.Variables() {
			if exposesRoutes(r.Type(), map[types.Type]bool{}) {
				out[fn.Name()] = true
			}
		}
	}
	return out
}

// mountScan reads the non-test files of pkgs (taskhttp itself excluded) for
// every reference to a route-exposing method of *taskhttp.Server, every read of
// a field holding the server (a store into it is the P7 build, not a read), and
// every reference to taskhttp.New. root makes the reported paths relative.
func mountScan(root string, pkgs []*packages.Package) (reach, builds []mountUse, err error) {
	var server *types.Named
	for _, p := range pkgs {
		if p.PkgPath == taskhttpPath && p.Types != nil {
			server, _ = p.Types.Scope().Lookup("Server").Type().(*types.Named)
		}
	}
	if server == nil {
		return nil, nil, fmt.Errorf("taskhttp.Server is not among the %d loaded packages: the scan would pass without looking", len(pkgs))
	}
	methods := routeMethods(server)
	if !methods["Handler"] || !methods["Routes"] {
		return nil, nil, fmt.Errorf("the route-exposing methods read off taskhttp.Server are %v, expected at least Handler and Routes: the type walk is not seeing the type", slices.Sorted(mapKeys(methods)))
	}
	for _, p := range pkgs {
		if p.PkgPath == taskhttpPath || p.TypesInfo == nil {
			continue
		}
		for _, f := range p.Syntax {
			name := p.Fset.File(f.Pos()).Name()
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			rel, rerr := filepath.Rel(root, name)
			if rerr != nil {
				rel = name
			}
			rel = filepath.ToSlash(rel)
			at := func(n ast.Node, what string) mountUse {
				return mountUse{file: rel, line: p.Fset.Position(n.Pos()).Line, what: what}
			}
			stored := map[*ast.SelectorExpr]bool{}
			ast.Inspect(f, func(n ast.Node) bool {
				if as, ok := n.(*ast.AssignStmt); ok {
					for _, l := range as.Lhs {
						if sel, ok := ast.Unparen(l).(*ast.SelectorExpr); ok {
							stored[sel] = true
						}
					}
				}
				return true
			})
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					fn, ok := p.TypesInfo.Uses[x].(*types.Func)
					if !ok || fn.Pkg() == nil || fn.Pkg().Path() != taskhttpPath {
						return true
					}
					fn = fn.Origin()
					recv := fn.Signature().Recv()
					switch {
					case recv == nil && fn.Name() == "New":
						builds = append(builds, at(x, "references taskhttp.New"))
					case recv != nil && isTaskhttpServer(recv.Type()) && methods[fn.Name()]:
						reach = append(reach, at(x, "references (*taskhttp.Server)."+fn.Name()))
					}
				case *ast.SelectorExpr:
					if sel := p.TypesInfo.Selections[x]; sel != nil && sel.Kind() == types.FieldVal &&
						isTaskhttpServer(sel.Type()) && !stored[x] {
						reach = append(reach, at(x, "reads the field "+x.Sel.Name+" holding the *taskhttp.Server"))
					}
				}
				return true
			})
		}
	}
	byPos := func(a, b mountUse) int {
		if c := strings.Compare(a.file, b.file); c != 0 {
			return c
		}
		if a.line != b.line {
			return a.line - b.line
		}
		return strings.Compare(a.what, b.what)
	}
	slices.SortFunc(reach, byPos)
	slices.SortFunc(builds, byPos)
	return reach, builds, nil
}

func mapKeys(m map[string]bool) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// loadCore type-checks the packages patterns name under the module at root,
// non-test files only. overlay, when non-nil, replaces or adds files (the
// regression probes below). It fails closed: any load or type error is an error,
// never a skip.
func loadCore(root string, overlay map[string][]byte, patterns ...string) ([]*packages.Package, error) {
	pkgs, err := typedload.Load(&packages.Config{
		Dir:     root,
		Overlay: overlay,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
	}, patterns...)
	if err != nil {
		return nil, err
	}
	var errs []string
	for _, p := range pkgs {
		for _, e := range p.Errors {
			errs = append(errs, e.Error())
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%d package error(s):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no package matched %v", patterns)
	}
	return pkgs, nil
}

// coreRoot is core's module root: two directories above this package.
func coreRoot(t testing.TB) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("core's go.mod is not at %s: %v", root, err)
	}
	return root
}

// anyCellWiderUntil5077 reports whether widerUntil5077 holds for some cell of
// the parity table's whole domain.
func anyCellWiderUntil5077() bool {
	for _, op := range []parityOp{opCancel, opDiscard, opView} {
		for _, ownRun := range []bool{false, true} {
			for _, viewer := range []bool{false, true} {
				if widerUntil5077(op, ownRun, viewer) {
					return true
				}
			}
		}
	}
	return false
}

// mountCondition is the rule over its two inputs: reach is what makes the
// routes live (see mountScan), wider is anyCellWiderUntil5077.
func mountCondition(reach []mountUse, builds []mountUse, wider bool) error {
	if wider && len(reach) > 0 {
		return fmt.Errorf("the task routes are mounted (non-test core code reaches the taskhttp.Server's routes: %v) while widerUntil5077 still lists cells where core is wider than HEAD: #5077 removes mayCancel's own-run arm first, then widerUntil5077 is deleted, then the mount", reach)
	}
	if wider && len(builds) > 1 {
		return fmt.Errorf("a second taskhttp.Server is built (%v; only %s builds one) while widerUntil5077 still lists cells where core is wider than HEAD: a server built anywhere else can be mounted without this guard seeing a read of kernelTasks.server; #5077 removes mayCancel's own-run arm first, then widerUntil5077 is deleted, then the mount", builds, p7Build)
	}
	return nil
}

// TestMountWaitsFor5077 pins the condition over the real core packages.
func TestMountWaitsFor5077(t *testing.T) {
	root := coreRoot(t)
	pkgs, err := loadCore(root, nil, "./...")
	if err != nil {
		t.Fatalf("loading core to scan for the task routes' mount: %v", err)
	}
	reach, builds, err := mountScan(root, pkgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(builds) == 0 || builds[0].file != p7Build {
		t.Fatalf("the scan met taskhttp.New at %v, not at %s: it would pass without looking at the P7 build", builds, p7Build)
	}
	if err := mountCondition(reach, builds, anyCellWiderUntil5077()); err != nil {
		t.Fatal(err)
	}
}

// TestMountCondition_FailsWhileWider: the rule goes red for a mounted route set
// or a second server with a wider cell, and only then.
func TestMountCondition_FailsWhileWider(t *testing.T) {
	one := []mountUse{{p7Build, 412, "references taskhttp.New"}}
	two := append(slices.Clone(one), mountUse{"app/x.go", 3, "references taskhttp.New"})
	read := []mountUse{{"kernel/http.go", 9, "references (*taskhttp.Server).Handler"}}
	for name, c := range map[string]struct {
		reach, builds []mountUse
		wider         bool
		wantErr       bool
	}{
		"dark, still wider":      {nil, one, true, false},
		"dark, not wider":        {nil, one, false, false},
		"mounted, not wider":     {read, one, false, false},
		"mounted, wider":         {read, one, true, true},
		"second server, wider":   {nil, two, true, true},
		"second server, aligned": {nil, two, false, false},
	} {
		if err := mountCondition(c.reach, c.builds, c.wider); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", name, err, c.wantErr)
		}
	}
}

// TestMountScan_SeesEverySpelling: probe files, added to the kernel package as
// an overlay (nothing on disk), are each seen by the scan, and the P7 build
// alone is not. The probes are the spellings that got past the earlier,
// lexical scan.
func TestMountScan_SeesEverySpelling(t *testing.T) {
	root := coreRoot(t)
	probe := func(body string) []byte {
		return []byte("package kernel\n\nimport \"" + taskhttpPath + "\"\n\nvar _ = taskhttp.Deps{}\n\n" + body)
	}
	dir := filepath.Join(root, "kernel")
	over := map[string][]byte{
		filepath.Join(dir, "zz_probe_call_local.go"):   probe("func probeCallLocal(srv *taskhttp.Server) { _ = srv.Handler() }\n"),
		filepath.Join(dir, "zz_probe_method_value.go"): probe("func probeMethodValue(srv *taskhttp.Server) { h := srv.Handler; _ = h }\n"),
		filepath.Join(dir, "zz_probe_method_expr.go"):  probe("var probeMethodExpr = (*taskhttp.Server).Routes\n"),
		filepath.Join(dir, "zz_probe_field_call.go"):   probe("func probeFieldCall(kt *kernelTasks) { _ = kt.server.Handler() }\n"),
		filepath.Join(dir, "zz_probe_field_read.go"):   probe("func probeFieldRead(kt *kernelTasks) bool { return kt.server != nil }\n"),
		filepath.Join(dir, "zz_probe_second_new.go"):   probe("func probeSecondNew() { _, _ = taskhttp.New(taskhttp.Deps{}) }\n"),
		filepath.Join(dir, "zz_probe_embedded.go"): probe("type probeEmbeds struct{ *taskhttp.Server }\n\n" +
			"func probeEmbedded(p probeEmbeds) { _ = p.Handler() }\n"),
		filepath.Join(dir, "zz_probe_store.go"): probe("func probeStore(kt *kernelTasks, srv *taskhttp.Server) { kt.server = srv }\n"),
	}
	pkgs, err := loadCore(root, over, "./kernel", "./internal/taskhttp")
	if err != nil {
		t.Fatal(err)
	}
	reach, builds, err := mountScan(root, pkgs)
	if err != nil {
		t.Fatal(err)
	}
	inReach := func(file string) bool {
		return slices.ContainsFunc(reach, func(u mountUse) bool { return u.file == "kernel/"+file })
	}
	inBuilds := func(file string) bool {
		return slices.ContainsFunc(builds, func(u mountUse) bool { return u.file == "kernel/"+file })
	}
	for _, f := range []string{"zz_probe_call_local.go", "zz_probe_method_value.go", "zz_probe_method_expr.go",
		"zz_probe_field_call.go", "zz_probe_field_read.go", "zz_probe_embedded.go"} {
		if !inReach(f) {
			t.Errorf("%s reaches the routes and the scan did not see it (reach: %v)", f, reach)
		}
	}
	if !inBuilds("zz_probe_second_new.go") {
		t.Errorf("a second taskhttp.New in %s was not seen (builds: %v)", "zz_probe_second_new.go", builds)
	}
	if inReach("zz_probe_store.go") || inReach("zz_probe_second_new.go") || inReach("tasks.go") {
		t.Errorf("a store into the field, a build, or the P7 build alone counts as reaching the routes (reach: %v)", reach)
	}
	if !inBuilds("tasks.go") {
		t.Errorf("the P7 build in tasks.go was not seen (builds: %v)", builds)
	}
}

// TestRouteMethods_DerivedFromTheType: the route-exposing methods are read off
// *taskhttp.Server, so a method added to it later is covered without an edit
// here.
func TestRouteMethods_DerivedFromTheType(t *testing.T) {
	root := coreRoot(t)
	pkgs, err := loadCore(root, nil, "./internal/taskhttp")
	if err != nil {
		t.Fatal(err)
	}
	var server *types.Named
	for _, p := range pkgs {
		if p.PkgPath == taskhttpPath {
			server, _ = p.Types.Scope().Lookup("Server").Type().(*types.Named)
		}
	}
	if server == nil {
		t.Fatal("taskhttp.Server not loaded")
	}
	got := slices.Sorted(mapKeys(routeMethods(server)))
	if want := []string{"Handler", "Routes"}; !slices.Equal(got, want) {
		t.Errorf("route-exposing methods of *taskhttp.Server = %v, want %v (a new one is a mount path: add a probe above and update this)", got, want)
	}
}
