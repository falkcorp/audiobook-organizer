// file: internal/arch/relay_after_sweep_test.go
// version: 0.1.0
// guid: d14b9b38-c94f-4169-a99b-2c156dcbcb3b
// last-edited: 2026-11-28

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// F5-18 ordering row 35: nothing that starts a run on the outbox's behalf may run
// before the restore sweep (the P4d tasks hook, executor.SweepRestoredRuns) has
// committed. The sweep ends every run the archive carried; a relay or a consumer
// that started a run first would have it ended, or worse would be started by a
// restored schedule or outbox row on the stored identity.
//
// The structure that makes it true is that the sweep is a restore hook, and hooks
// run in P4d, before the kernel's startTasks, and the only things that dispatch
// (the executor's Run and the scheduler's Run) are called from startTasks. This
// guard pins the sites that would break it when the outbox relay is wired (F6-03):
//
//   - The relay's two starters, outbox.BindRuns (after which the relay and the
//     consumers start runs) and the kernel's startNudger (the goroutine that
//     starts the relay when a Stage commits), may be named only from startTasks or
//     from a function that only startTasks reaches. "Named" is any use of the
//     name, a call, a method value, an assignment or an argument, because a value
//     can be called later from anywhere. A function that is exported is reachable
//     from outside the package, so it is never "only startTasks reaches"; a
//     function whose name is used as a value anywhere counts that use as a caller.
//   - The executor's and the scheduler's dispatch roots (the kernel's exec and
//     sched fields) may have Run called, or taken as a value, only in startTasks,
//     and the fields themselves may not leave a function as a bare value (an alias
//     can call Run later): the one function that returns the executor as a value
//     is TaskClient, whose result type tasks.Client has no Run, and the guard
//     checks that type.
//
// core/outbox/ is exempt from the starter rule: it declares BindRuns and its own
// code binds and starts its relay; the rule is about the kernel's and everyone
// else's calls into it.
//
// Not covered, and named in todo.d/2026-11-28-relay-kind-registration-guard-gap.md:
// a relay kind registered with the outbox that dispatches when delivered (the
// consumers start runs through the handle BindRuns gives them, so the order
// there rests on BindRuns being called after the sweep, which this guard pins,
// not on the registration).
//
// Today the kernel makes none of the starter uses (F6-03 is not stacked), so that
// half of the guard finds no site; the anchors keep it from going vacuous: the
// two starter declarations must still exist under their names (so a rename is a
// failure, not a silent pass), startTasks and its two Run calls must be found,
// and the sweep hook must still call SweepRestoredRuns.

// relayStarters are the method names whose call starts runs on the relay's behalf.
var relayStarters = map[string]bool{"startNudger": true, "BindRuns": true}

const (
	kernelDir       = "core/kernel/"
	startTasksName  = "startTasks"
	restoreHookFile = "core/kernel/restore_hooks.go"
)

// kernelFunc is a function or method of package kernel.
type kernelFunc struct {
	name string
	file string
	body *ast.BlockStmt
	// result is the declared result type, as source text ("" for none or several).
	result string
}

// relayAfterSweepProblems judges production files (slash-separated paths from the
// repository root).
func relayAfterSweepProblems(files map[string][]byte) []string {
	var out []string
	fset := token.NewFileSet()
	var funcs []kernelFunc
	parsed := map[string]*ast.File{}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if !strings.HasPrefix(p, "core/") || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, files[p], parser.SkipObjectResolution)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: unparsable: %v", p, err))
			continue
		}
		parsed[p] = f
		if strings.HasPrefix(p, kernelDir) && !strings.Contains(strings.TrimPrefix(p, kernelDir), "/") {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
					res := ""
					if fd.Type.Results != nil && len(fd.Type.Results.List) == 1 && len(fd.Type.Results.List[0].Names) <= 1 {
						res = types.ExprString(fd.Type.Results.List[0].Type)
					}
					funcs = append(funcs, kernelFunc{fd.Name.Name, p, fd.Body, res})
				}
			}
		}
	}

	// Anchors.
	var start *kernelFunc
	for i := range funcs {
		if funcs[i].name == startTasksName {
			start = &funcs[i]
		}
	}
	if start == nil {
		return append(out, "core/kernel declares no startTasks: the guard cannot find the one place the executor and the scheduler are started")
	}
	for _, recv := range []string{"exec", "sched"} {
		if !callsRunOn(start.body, recv) {
			out = append(out, fmt.Sprintf("%s: startTasks no longer calls kt.%s.Run: the guard's anchor for the dispatch roots is gone", start.file, recv))
		}
	}
	if hook := parsed[restoreHookFile]; hook == nil || !callsNamed(hook, "SweepRestoredRuns") {
		out = append(out, restoreHookFile+" does not call SweepRestoredRuns: the sweep the relay must follow is not a restore hook")
	}

	for _, a := range starterDecls {
		if !declaresFunc(parsed[a.file], a.name) {
			out = append(out, fmt.Sprintf("%s declares no %s: the guard's anchor for the relay's starter is gone (a rename would leave the starter rule vacuous)", a.file, a.name))
		}
	}

	// Dispatch roots: the executor's and the scheduler's Run only from startTasks,
	// and neither field leaves a function as a value.
	for _, fn := range funcs {
		if fn.name == startTasksName {
			continue
		}
		for _, u := range dispatchRootUses(fn) {
			out = append(out, fmt.Sprintf("%s:%d: %s %s outside startTasks: runs could dispatch before the restore sweep's boot step finished", fn.file, fset.Position(u.pos).Line, fn.name, u.what))
		}
	}

	// Callers by simple name, for the reachability of a relay starter's caller. A
	// use of a kernel function's name as a value (a method value, an argument, an
	// assignment) is a way to call it later from anywhere, so it counts as a caller
	// like a call does.
	declared := map[string]bool{}
	for _, fn := range funcs {
		declared[fn.name] = true
	}
	callers := map[string][]string{}
	for _, fn := range funcs {
		ast.Inspect(fn.body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && declared[id.Name] {
				callers[id.Name] = append(callers[id.Name], fn.name)
			}
			return true
		})
	}
	var onlyFromStart func(name string, seen map[string]bool) bool
	onlyFromStart = func(name string, seen map[string]bool) bool {
		if name == startTasksName {
			return true
		}
		if isExported(name) {
			return false // callable from outside the package, whoever else calls it
		}
		if seen[name] {
			return true // a cycle adds no other way in
		}
		seen[name] = true
		cs := callers[name]
		if len(cs) == 0 {
			return false // nothing reaches it from startTasks
		}
		for _, c := range cs {
			if !onlyFromStart(c, seen) {
				return false
			}
		}
		return true
	}

	// Relay starters, named anywhere in core production code outside the outbox
	// package that declares them.
	for _, p := range paths {
		f := parsed[p]
		if f == nil || strings.HasPrefix(p, "core/outbox/") {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			inKernel := strings.HasPrefix(p, kernelDir) && !strings.Contains(strings.TrimPrefix(p, kernelDir), "/")
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok || !relayStarters[id.Name] {
					return true
				}
				line := fset.Position(id.Pos()).Line
				switch {
				case !inKernel:
					out = append(out, fmt.Sprintf("%s:%d: %s names %s outside the kernel: only startTasks may start the relay's runs", p, line, fd.Name.Name, id.Name))
				case fd.Name.Name == id.Name:
					// a starter naming itself (recursion) is not a way in
				case !onlyFromStart(fd.Name.Name, map[string]bool{}):
					out = append(out, fmt.Sprintf("%s:%d: %s names %s and is reachable other than through startTasks: the relay could start before the restore sweep committed", p, line, fd.Name.Name, id.Name))
				}
				return true
			})
		}
	}
	return out
}

// calleeName is the simple name of the function or method call invokes.
func calleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// starterDecl is where a relay starter is declared.
type starterDecl struct{ file, name string }

var starterDecls = []starterDecl{
	{"core/kernel/outbox.go", "startNudger"},
	{"core/outbox/outbox.go", "BindRuns"},
}

// declaresFunc reports whether f declares a function or method named name.
func declaresFunc(f *ast.File, name string) bool {
	if f == nil {
		return false
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name {
			return true
		}
	}
	return false
}

func isExported(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

// rootUse is a use of a dispatch root that can reach its Run.
type rootUse struct {
	pos  token.Pos
	what string
}

// taskClientName is the one kernel function allowed to return the executor as a
// value, because its result type has no Run.
const (
	taskClientName   = "TaskClient"
	taskClientResult = "tasks.Client"
)

// dispatchRootUses finds, in fn, every use of the kernel's exec or sched field
// that can reach its Run: a selection of Run on it (called, deferred, started
// with go, or taken as a method value), and the field itself used as a value
// (assigned to a variable, passed, returned, put in a literal), because an alias
// calls Run later and the guard would not see it. Allowed: another method
// selected on it (Shutdown, Stop, Members), a comparison with nil, and being
// assigned to (the constructor), and fn TaskClient returning exec when its
// declared result is tasks.Client.
func dispatchRootUses(fn kernelFunc) []rootUse {
	var out []rootUse
	var stack []ast.Node
	ast.Inspect(fn.body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		defer func() { stack = append(stack, n) }()
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "exec" && sel.Sel.Name != "sched") {
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		switch p := parent.(type) {
		case *ast.SelectorExpr:
			if p.X == sel {
				if p.Sel.Name == "Run" {
					out = append(out, rootUse{sel.Pos(), fmt.Sprintf("uses kt.%s.Run", sel.Sel.Name)})
				}
				return true // another method: Shutdown, Stop, Members
			}
		case *ast.AssignStmt:
			for _, l := range p.Lhs {
				if l == sel {
					return true
				}
			}
		case *ast.BinaryExpr:
			other := p.X
			if other == sel {
				other = p.Y
			}
			if id, ok := other.(*ast.Ident); ok && id.Name == "nil" && (p.Op == token.EQL || p.Op == token.NEQ) {
				return true
			}
		case *ast.ReturnStmt:
			if fn.name == taskClientName && fn.result == taskClientResult {
				return true
			}
		}
		out = append(out, rootUse{sel.Pos(), fmt.Sprintf("lets kt.%s escape as a value (an alias can call Run later)", sel.Sel.Name)})
		return true
	})
	return out
}

// firstRunOn finds a call <base>.<recv>.Run(...) in body, on any base.
func firstRunOn(body *ast.BlockStmt, recv string) (token.Pos, bool) {
	var pos token.Pos
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Run" {
			return true
		}
		inner, ok := sel.X.(*ast.SelectorExpr)
		if !ok || inner.Sel.Name != recv {
			return true
		}
		// Any base: kt.exec.Run, k.tasks.exec.Run and a local alias's x.exec.Run
		// are all the dispatch root.
		pos, found = call.Pos(), true
		return true
	})
	return pos, found
}

func callsRunOn(body *ast.BlockStmt, recv string) bool {
	_, ok := firstRunOn(body, recv)
	return ok
}

// callsNamed reports whether f calls a function or method named name.
func callsNamed(f *ast.File, name string) bool {
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calleeName(call) == name {
			found = true
		}
		return !found
	})
	return found
}

// TestRelayStartsOnlyAfterTheRestoreSweep pins the real tree.
func TestRelayStartsOnlyAfterTheRestoreSweep(t *testing.T) {
	if probs := relayAfterSweepProblems(productionGoFiles(t)); len(probs) > 0 {
		t.Fatalf("ordering row 35: found %d problem(s):\n%s", len(probs), strings.Join(probs, "\n"))
	}
}

// TestRelayAfterSweepGuard_CatchesEachBypass: the guard fails on each way a relay
// starter or a dispatch root could run before the boot's restore step is done.
func TestRelayAfterSweepGuard_CatchesEachBypass(t *testing.T) {
	const tasksGo = "core/kernel/tasks.go"
	const base = "package kernel\n\nfunc (k *Kernel) constructTasks() error { return nil }\n\n" +
		"func (k *Kernel) startTasks() error {\n\tkt := k.tasks\n\t_ = kt.exec.Run(nil)\n\tgo func() { _ = kt.sched.Run(nil) }()\n\t%s\n\treturn nil\n}\n\n%s"
	hook := "package kernel\n\nfunc hook() { _ = executor.SweepRestoredRuns }\n\nfunc init() { executor.SweepRestoredRuns() }\n"
	build := func(inStart, extra string) map[string][]byte {
		return map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, inStart, extra)), restoreHookFile: []byte(hook)}
	}
	// The declarations the guard anchors on: present in every tree below unless a
	// case removes one.
	const nudgerFile, bindFile = "core/kernel/outbox.go", "core/outbox/outbox.go"
	nudgerDecl := []byte("package kernel\n\nfunc (ko *kernelOutbox) startNudger(ctx any) {}\n")
	bindDecl := []byte("package outbox\n\nfunc (o *Outbox) BindRuns(r any) {}\n")
	type bypass struct {
		files map[string][]byte
		want  string
		bare  bool // no anchor files added: the case supplies its own
	}
	cases := map[string]bypass{
		"today's shape (no starter anywhere) is clean": {files: build("", "")},
		"a starter called in startTasks":               {files: build("k.ob.BindRuns(nil)\n\tko.startNudger(nil)", "")},
		"a starter in a helper only startTasks calls":  {files: build("k.startRelay()", "func (k *Kernel) startRelay() { k.ob.BindRuns(nil) }\n")},
		"a starter in constructTasks": {
			files: map[string][]byte{tasksGo: []byte(strings.Replace(fmt.Sprintf(base, "", ""), "constructTasks() error { return nil }", "constructTasks() error { k.ob.BindRuns(nil); return nil }", 1)), restoreHookFile: []byte(hook)},
			want:  "reachable other than through startTasks",
		},
		"a starter in a helper construct also calls": {
			files: map[string][]byte{tasksGo: []byte(strings.Replace(fmt.Sprintf(base, "k.startRelay()", "func (k *Kernel) startRelay() { k.ob.BindRuns(nil) }\n"), "constructTasks() error { return nil }", "constructTasks() error { k.startRelay(); return nil }", 1)), restoreHookFile: []byte(hook)},
			want:  "reachable other than through startTasks",
		},
		"a starter in a helper nothing calls": {files: build("", "func (k *Kernel) orphan() { ko.startNudger(nil) }\n"), want: "reachable other than through startTasks"},
		"a starter outside the kernel": {
			files: map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, "", "")), restoreHookFile: []byte(hook),
				"core/integrations/notify/relay.go": []byte("package notify\n\nfunc wire(o interface{ BindRuns(any) }) { o.BindRuns(nil) }\n")},
			want: "outside the kernel",
		},
		"the executor run outside startTasks":    {files: build("", "func (k *Kernel) early() { kt := k.tasks; _ = kt.exec.Run(nil) }\n"), want: "outside startTasks"},
		"the executor run through a longer path": {files: build("", "func (k *Kernel) early() { _ = k.tasks.exec.Run(nil) }\n"), want: "outside startTasks"},
		"the scheduler run outside startTasks":   {files: build("", "func (k *Kernel) early() { kt := k.tasks; go kt.sched.Run(nil) }\n"), want: "outside startTasks"},
		"startTasks is gone":                     {files: map[string][]byte{tasksGo: []byte("package kernel\n\nfunc other() {}\n"), restoreHookFile: []byte(hook)}, want: "declares no startTasks"},
		"startTasks no longer runs the scheduler": {
			files: map[string][]byte{tasksGo: []byte("package kernel\n\nfunc (k *Kernel) startTasks() error { kt := k.tasks; _ = kt.exec.Run(nil); return nil }\n"), restoreHookFile: []byte(hook)},
			want:  "kt.sched.Run",
		},
		"the sweep is no longer a hook": {files: map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, "", "")), restoreHookFile: []byte("package kernel\n")}, want: "does not call SweepRestoredRuns"},

		// The reviewer's bypass shapes: a dispatch root or a starter used as a value.
		"the executor aliased, then run": {
			files: build("", "func (k *Kernel) early() { x := k.tasks.exec; _ = x.Run(nil) }\n"), want: "lets kt.exec escape as a value"},
		"the executor's Run taken as a method value, then run": {
			files: build("", "func (k *Kernel) early() { run := k.tasks.exec.Run; go run(nil) }\n"), want: "uses kt.exec.Run"},
		"the scheduler's Run passed to a group": {
			files: build("", "func (k *Kernel) early(g interface{ Go(func(any) error) }) { g.Go(k.tasks.sched.Run) }\n"), want: "uses kt.sched.Run"},
		"the scheduler passed on as a value": {
			files: build("", "func (k *Kernel) early() { hand(k.tasks.sched) }\n"), want: "lets kt.sched escape as a value"},
		"a starter stored as a method value": {
			files: build("", "func (k *Kernel) early() { k.cb = k.ob.BindRuns }\n"), want: "reachable other than through startTasks"},
		"a starter's method value taken in startTasks is clean": {files: build("k.cb = k.ob.BindRuns", "")},
		"a starter stored as a value outside the kernel": {
			files: map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, "", "")), restoreHookFile: []byte(hook),
				"core/integrations/notify/relay.go": []byte("package notify\n\nfunc wire(o any) { cb = o.(interface{ BindRuns(any) }).BindRuns }\n")},
			want: "outside the kernel",
		},
		"an exported helper that calls a starter": {files: build("k.StartRelay()", "func (k *Kernel) StartRelay() { k.ob.BindRuns(nil) }\n"), want: "reachable other than through startTasks"},
		"an unexported helper startTasks calls but also passed on as a value": {
			files: map[string][]byte{tasksGo: []byte(strings.Replace(fmt.Sprintf(base, "k.startRelay()", "func (k *Kernel) startRelay() { k.ob.BindRuns(nil) }\n"), "constructTasks() error { return nil }", "constructTasks() error { k.hooks = append(k.hooks, k.startRelay); return nil }", 1)), restoreHookFile: []byte(hook)},
			want:  "reachable other than through startTasks",
		},
		"the executor returned by a function other than TaskClient": {
			files: build("", "func (k *Kernel) Exec() any { return k.tasks.exec }\n"), want: "lets kt.exec escape as a value"},
		"TaskClient returns the executor as tasks.Client is clean": {files: build("", "func (k *Kernel) TaskClient() tasks.Client { return k.tasks.exec }\n")},
		"TaskClient whose result type changed": {
			files: build("", "func (k *Kernel) TaskClient() tasks.Executor { return k.tasks.exec }\n"), want: "lets kt.exec escape as a value"},
		"the executor compared with nil and assigned is clean": {files: build("", "func (k *Kernel) probe() bool { k.tasks.exec = nil; return k.tasks.exec == nil }\n")},
		"another method on the executor is clean":              {files: build("", "func (k *Kernel) stop() { _ = k.tasks.exec.Shutdown(nil) }\n")},
		"the startNudger declaration is gone": {
			files: map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, "", "")), restoreHookFile: []byte(hook), nudgerFile: []byte("package kernel\n"), bindFile: bindDecl},
			want:  "declares no startNudger", bare: true},
		"the BindRuns declaration is gone": {
			files: map[string][]byte{tasksGo: []byte(fmt.Sprintf(base, "", "")), restoreHookFile: []byte(hook), nudgerFile: nudgerDecl, bindFile: []byte("package outbox\n")},
			want:  "declares no BindRuns", bare: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(c.files)
			if !c.bare {
				files[nudgerFile], files[bindFile] = nudgerDecl, bindDecl
			}
			probs := relayAfterSweepProblems(files)
			if c.want == "" {
				if len(probs) != 0 {
					t.Fatalf("clean tree flagged: %v", probs)
				}
				return
			}
			for _, p := range probs {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("problems %v, want one containing %q", probs, c.want)
		})
	}
}
