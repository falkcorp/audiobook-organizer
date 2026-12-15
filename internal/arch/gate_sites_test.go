// file: internal/arch/gate_sites_test.go
// guid: 7e21c9d4-5b08-4a73-9f16-c3d8e0a4b592

package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/falkcorp/mediacore/archtest/typedload"
)

// The second hand-rolled gate (F5-18 Requires/Batchable). A kind that must wait
// for a requirement before it starts declares tasks.Debounce (Requires, Recheck):
// core holds each subject, asks the requirement, and flushes the ready ones as
// one run, with the pause, shutdown and restart rules the executor owns. What
// this file refuses is the way the registry did it: a timer in a plugin that
// calls Start (or StartIn, or RC.Enqueue) when it fires. Two guards and one
// fixture package:
//
//   - G1 (TestGateSites_NoStartBehindATimer): typed, over the packages that
//     import core's tasks package (tasksImporters). A selection of a start
//     reached from a time.AfterFunc callback, or in a function that receives
//     from a time channel, is a finding. The allowlist is empty.
//   - G2 (TestGateNames_NoOneReadsTheLegacyBatchBucket): the legacy bucket's
//     method names and key prefix appear only in the packages that own them.
//   - The fixture internal/arch/testdata/gate/bypass holds each way round G1
//     the design lists, and TestGateSites_EachBypassFailsTheGuard requires G1 to
//     report every one and none of the pass functions.
//
// The limits of G1 are the limits of a one-level scan: a start reached through a
// call chain more than one named function deep from the timer callback is not
// seen, and a time channel passed to another package is not seen. They are the
// reason the executor, not this guard, is the gate: this only keeps a second
// gate from appearing unnoticed.

// gateStartNames are the methods whose selection is a start of a task kind:
// tasks.Client.Start, tasks.Stager.StartIn and tasks.RC.Enqueue.
var gateStartNames = []string{"Start", "StartIn", "Enqueue"}

// startRef is one start method of core's tasks package as a package sees it.
type startRef struct {
	fn *types.Func
}

func (r startRef) sig() *types.Signature { return r.fn.Type().(*types.Signature) }

// startRefs are tasks.Client.Start, tasks.Stager.StartIn and tasks.RC.Enqueue as
// p sees them (none when p does not reach the tasks package).
func startRefs(p *packages.Package) []startRef {
	var tp *types.Package
	if p.Types != nil && p.Types.Path() == tasksPkgPath {
		tp = p.Types
	}
	if p.Types != nil {
		for _, imp := range p.Types.Imports() {
			if imp.Path() == tasksPkgPath {
				tp = imp
			}
		}
	}
	if tp == nil {
		return nil
	}
	var out []startRef
	for _, c := range []struct{ typ, method string }{{"Client", "Start"}, {"Stager", "StartIn"}, {"RC", "Enqueue"}} {
		obj := tp.Scope().Lookup(c.typ)
		if obj == nil {
			continue
		}
		recv := obj.Type()
		if _, iface := recv.Underlying().(*types.Interface); !iface {
			recv = types.NewPointer(recv)
		}
		m, _, _ := types.LookupFieldOrMethod(recv, true, tp, c.method)
		if f, ok := m.(*types.Func); ok {
			out = append(out, startRef{fn: f})
		}
	}
	return out
}

func sameShape(a, b *types.Signature) bool {
	return types.Identical(a.Params(), b.Params()) && types.Identical(a.Results(), b.Results())
}

// isStartSelection reports whether sel selects one of refs: the method itself
// (a call, a method value or a method expression), or the method of an interface
// with the same name and exact signature (an interface wrapper).
func isStartSelection(info *types.Info, sel *ast.SelectorExpr, refs []startRef) bool {
	if !slices.Contains(gateStartNames, sel.Sel.Name) {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	_, onInterface := s.Recv().Underlying().(*types.Interface)
	for _, r := range refs {
		if fn == r.fn || fn.Origin() == r.fn {
			return true
		}
		if onInterface && fn.Name() == r.fn.Name() && sameShape(fn.Type().(*types.Signature), r.sig()) {
			return true
		}
	}
	return false
}

// isStartValueCall reports whether call calls a function value of a start's exact
// signature: f := c.Start taken outside a timer callback and called inside it
// selects nothing there, so the call is recognised by what is called.
func isStartValueCall(info *types.Info, call *ast.CallExpr, refs []startRef) bool {
	t := info.TypeOf(call.Fun)
	if t == nil {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}
	return slices.ContainsFunc(refs, func(r startRef) bool { return sameShape(sig, r.sig()) })
}

// startSites are the positions in body (nested literals included) of a start.
func startSites(info *types.Info, body ast.Node, refs []startRef) []token.Pos {
	var out []token.Pos
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if isStartSelection(info, n, refs) {
				out = append(out, n.Pos())
			}
		case *ast.CallExpr:
			if _, isSel := n.Fun.(*ast.SelectorExpr); !isSel && isStartValueCall(info, n, refs) {
				out = append(out, n.Pos())
			}
		}
		return true
	})
	return out
}

// calleeFunc is the function a call's Fun names, through any import alias.
func calleeFunc(info *types.Info, fun ast.Expr) *types.Func {
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	return fn
}

// isTimeChan reports whether t is a receive-only channel of time.Time: what
// time.After and a Ticker's or Timer's C give.
func isTimeChan(t types.Type) bool {
	if t == nil {
		return false
	}
	ch, ok := t.Underlying().(*types.Chan)
	if !ok || ch.Dir() != types.RecvOnly {
		return false
	}
	n, ok := ch.Elem().(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "time" && n.Obj().Name() == "Time"
}

// gateFinding is one start behind a timer.
type gateFinding struct {
	Func string // the function holding the start
	Rule string // "afterfunc" or "timer-loop"
	Pos  token.Position
}

// gateFindings are the starts behind a timer in the non-test files of p.
func gateFindings(p *packages.Package) []gateFinding {
	refs := startRefs(p)
	if len(refs) == 0 {
		return nil
	}
	info := p.TypesInfo
	var out []gateFinding
	seen := map[token.Pos]bool{}
	report := func(fn, rule string, pos token.Pos) {
		if seen[pos] {
			return
		}
		seen[pos] = true
		out = append(out, gateFinding{Func: fn, Rule: rule, Pos: p.Fset.Position(pos)})
	}

	// The declaration of every function of the package, to follow a named
	// function handed to time.AfterFunc one level.
	decls := map[*types.Func]*ast.FuncDecl{}
	var files []*ast.File
	for _, f := range p.Syntax {
		if strings.HasSuffix(p.Fset.File(f.Pos()).Name(), "_test.go") {
			continue
		}
		files = append(files, f)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				if fn, ok := info.Defs[fd.Name].(*types.Func); ok {
					decls[fn] = fd
				}
			}
		}
	}

	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			// A literal held in a local variable, to follow time.AfterFunc(d, flush).
			lits := map[types.Object]*ast.FuncLit{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || len(as.Lhs) != len(as.Rhs) {
					return true
				}
				for i, rhs := range as.Rhs {
					lit, isLit := rhs.(*ast.FuncLit)
					id, isID := as.Lhs[i].(*ast.Ident)
					if isLit && isID {
						if obj := info.ObjectOf(id); obj != nil {
							lits[obj] = lit
						}
					}
				}
				return true
			})

			hasTimerChan := false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					fn := calleeFunc(info, n.Fun)
					if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "time" || fn.Name() != "AfterFunc" || len(n.Args) != 2 {
						return true
					}
					switch cb := ast.Unparen(n.Args[1]).(type) {
					case *ast.FuncLit:
						for _, pos := range startSites(info, cb.Body, refs) {
							report(fd.Name.Name, "afterfunc", pos)
						}
					case *ast.Ident, *ast.SelectorExpr:
						if lit := lits[identObj(info, cb)]; lit != nil {
							for _, pos := range startSites(info, lit.Body, refs) {
								report(fd.Name.Name, "afterfunc", pos)
							}
						} else if target, ok := identObj(info, cb).(*types.Func); ok && decls[target] != nil {
							for _, pos := range startSites(info, decls[target].Body, refs) {
								report(target.Name(), "afterfunc", pos)
							}
						}
					}
				case *ast.RangeStmt:
					if isTimeChan(info.TypeOf(n.X)) {
						hasTimerChan = true
					}
				case *ast.UnaryExpr:
					if n.Op == token.ARROW && isTimeChan(info.TypeOf(n.X)) {
						hasTimerChan = true
					}
				}
				return true
			})
			if hasTimerChan {
				for _, pos := range startSites(info, fd.Body, refs) {
					report(fd.Name.Name, "timer-loop", pos)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pos.Offset < out[j].Pos.Offset })
	return out
}

// identObj is the object an identifier or a selector's field names.
func identObj(info *types.Info, e ast.Expr) types.Object {
	switch e := e.(type) {
	case *ast.Ident:
		return info.ObjectOf(e)
	case *ast.SelectorExpr:
		return info.ObjectOf(e.Sel)
	}
	return nil
}

// TestGateSites_NoStartBehindATimer is G1 over the root module: no non-test file
// starts a kind (Client.Start, Stager.StartIn, RC.Enqueue) from a time.AfterFunc
// callback or in a function that receives from a time channel. The allowlist is
// empty: a kind that must wait declares tasks.Debounce, and core is the gate.
func TestGateSites_NoStartBehindATimer(t *testing.T) {
	root := repoRootForViper(t)
	pkgs := tasksImporters(t, root)
	if len(pkgs) == 0 {
		t.Fatal("no package of the root module imports the tasks package: the scan is broken, not the code")
	}
	seen := map[string]bool{}
	for _, tp := range pkgs {
		for _, f := range gateFindings(tp.pkg) {
			rel, err := filepath.Rel(root, f.Pos.Filename)
			if err != nil {
				t.Fatal(err)
			}
			key := filepath.ToSlash(rel) + ":" + strconv.Itoa(f.Pos.Line)
			if seen[key] {
				continue
			}
			seen[key] = true
			t.Errorf("%s (in %s, tag set %s) starts a task kind from behind a timer (%s): a kind that must wait declares tasks.Debounce with Requires and core holds and flushes it; do not hand-roll the gate", key, f.Func, tp.set, f.Rule)
		}
	}
}

// TestGateSites_EachBypassFailsTheGuard runs G1's scanner over the fixture
// package, which holds the bypass table's type-checked rows (1 to 7; rows 8 and 9
// are G2's, below) and four functions it must leave alone. Each row must be
// reported in the function that holds the start, with the rule that finds it.
func TestGateSites_EachBypassFailsTheGuard(t *testing.T) {
	root := repoRootForViper(t)
	pkgs, err := typedload.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedTypes |
			packages.NeedSyntax | packages.NeedTypesInfo,
		Dir: root,
	}, "./internal/arch/testdata/gate/bypass")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("the fixture did not type-check: %d packages, errors %v", len(pkgs), pkgs[0].Errors)
	}
	byFunc := map[string][]string{}
	for _, f := range gateFindings(pkgs[0]) {
		byFunc[f.Func] = append(byFunc[f.Func], f.Rule)
	}
	for _, row := range []struct{ name, fn, rule string }{
		{"1 AfterFunc literal", "bypass1AfterFuncLit", "afterfunc"},
		{"2 method value called in the literal", "bypass2MethodValue", "afterfunc"},
		{"3 named flush calling rc.Enqueue", "bypass3Flush", "afterfunc"},
		{"3b local variable holding the literal", "bypass3bLocalFlush", "afterfunc"},
		{"4 ticker loop calling StartIn", "bypass4TickerLoop", "timer-loop"},
		{"5 select on time.After", "bypass5Select", "timer-loop"},
		{"6 aliased import of time", "bypass6Aliased", "afterfunc"},
		{"7 interface wrapper with Start's signature", "bypass7Wrapper", "afterfunc"},
	} {
		if !slices.Contains(byFunc[row.fn], row.rule) {
			t.Errorf("bypass row %q: %s is not reported under rule %s (reported: %v): the guard does not see this way round it", row.name, row.fn, row.rule, byFunc[row.fn])
		}
	}
	for _, fn := range []string{"passPlainStart", "passAfterFuncNoStart", "passTickerNoStart", "passOtherStart", "passDoneSelect"} {
		if got := byFunc[fn]; len(got) > 0 {
			t.Errorf("%s is reported under %v: the guard flags something that is not a start behind a timer", fn, got)
		}
	}
}

// gateOwners are the directories that own the legacy batch bucket: m4 imports
// its rows into core's debounce family, flipshape keeps the family as a
// retired claim after R3 deletes m4, registry is the HEAD implementation the
// flip deletes, and the store layer defines the methods and the key (its
// interface, the Pebble implementation, the mocks and the test adapter). Nothing
// else names them.
var gateOwners = []string{
	"internal/books/cutover/m4/",
	"internal/books/flipshape/",
	"internal/operations/registry/",
	"internal/books/store/",
	"pkg/ops/opstest/",
	"scripts/r2corpus/overlay/",
}

var gateBucketNames = []string{"AddToBatchBucket", "ListBatchBucket", "ClearBatchBucket"}

const gateBucketPrefix = "op:batch:"

// gateNameFindings are the files (slash paths) outside the owners that name a
// legacy bucket method (any identifier, a selector or a declaration) or contain
// the key prefix in a string literal.
func gateNameFindings(files map[string][]byte) []string {
	var out []string
	for path, src := range files {
		if slices.ContainsFunc(gateOwners, func(o string) bool { return strings.HasPrefix(path, o) }) {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		if err != nil {
			out = append(out, path+": does not parse: "+err.Error())
			continue
		}
		hit := ""
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				if slices.Contains(gateBucketNames, n.Name) {
					hit = n.Name
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, gateBucketPrefix) {
					hit = gateBucketPrefix
				}
			}
			return true
		})
		if hit != "" {
			out = append(out, path+" names "+hit)
		}
	}
	sort.Strings(out)
	return out
}

// TestGateNames_NoOneReadsTheLegacyBatchBucket is G2: the legacy batch bucket is
// read and written by m4's import and the registry until the flip deletes it, and
// by the store that implements it; a debounce kind's holds are core's rows, and a
// plugin that names the legacy bucket is building the old gate again.
func TestGateNames_NoOneReadsTheLegacyBatchBucket(t *testing.T) {
	files := productionGoFiles(t)
	if len(files) < 100 {
		t.Fatalf("%d production files read: the scan is broken, not the code", len(files))
	}
	for _, f := range gateNameFindings(files) {
		t.Errorf("%s outside the packages that own the legacy batch bucket: a kind that holds subjects declares tasks.Debounce", f)
	}
}

// TestGateNames_EachBypassFailsTheGuard is bypass rows 8 and 9: the store method
// reintroduced under a plugin, and the key prefix reintroduced as a literal; and
// a file in an owner, which must pass.
func TestGateNames_EachBypassFailsTheGuard(t *testing.T) {
	files := map[string][]byte{
		"internal/plugins/gotham/row8.go":       []byte("package gotham\n\nfunc add(s interface{ AddToBatchBucket(string, any) error }) error { return s.AddToBatchBucket(\"clues\", nil) }\n"),
		"internal/plugins/gotham/row9.go":       []byte("package gotham\n\nconst key = \"op:batch:\" + \"clues\"\n"),
		"internal/plugins/gotham/ok.go":         []byte("package gotham\n\nfunc ok() string { return \"op:batch\" }\n"),
		"internal/books/cutover/m4/owner.go":    []byte("package m4\n\nfunc own(s interface{ ListBatchBucket(string) error }) error { return s.ListBatchBucket(\"op:batch:x\") }\n"),
		"internal/operations/registry/owner.go": []byte("package registry\n\nvar k = \"op:batch:\"\n"),
	}
	got := gateNameFindings(files)
	want := []string{
		"internal/plugins/gotham/row8.go names AddToBatchBucket",
		"internal/plugins/gotham/row9.go names op:batch:",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings %v, want %v: row 8 (the method) and row 9 (the literal) must each be reported, and the owners and a near-miss literal must pass", got, want)
	}
}
