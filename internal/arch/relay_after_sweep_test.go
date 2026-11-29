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
	"sort"
	"strings"
	"testing"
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
// guard pins the three sites that would break it when the outbox relay is wired
// (F6-03): the relay's two starters, outbox.BindRuns (after which the relay and
// the consumers start runs) and the kernel's startNudger (the goroutine that
// starts the relay when a Stage commits), may only be called from startTasks or
// from a function that only startTasks reaches; and executor.Run and scheduler.Run
// may only be called from startTasks. The relay's schedule tick needs the
// scheduler, so it is covered by the second rule.
//
// Today the kernel makes none of the two starter calls (F6-03 is not stacked),
// so that half of the guard is vacuous and says so by finding no site; the
// anchors keep it from going vacuous by a rename: startTasks and its two Run
// calls must be found, and the sweep hook must still call SweepRestoredRuns.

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
					funcs = append(funcs, kernelFunc{fd.Name.Name, p, fd.Body})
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

	// Dispatch roots: executor.Run and scheduler.Run only from startTasks.
	for _, fn := range funcs {
		if fn.name == startTasksName {
			continue
		}
		for _, recv := range []string{"exec", "sched"} {
			if pos, ok := firstRunOn(fn.body, recv); ok {
				out = append(out, fmt.Sprintf("%s:%d: %s calls kt.%s.Run outside startTasks: runs could dispatch before the restore sweep's boot step finished", fn.file, fset.Position(pos).Line, fn.name, recv))
			}
		}
	}

	// Callers by simple name, for the reachability of a relay starter's caller.
	callers := map[string][]string{}
	for _, fn := range funcs {
		ast.Inspect(fn.body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if name := calleeName(call); name != "" {
					callers[name] = append(callers[name], fn.name)
				}
			}
			return true
		})
	}
	var onlyFromStart func(name string, seen map[string]bool) bool
	onlyFromStart = func(name string, seen map[string]bool) bool {
		if name == startTasksName {
			return true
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

	// Relay starters, anywhere in core production code outside the outbox package
	// that declares them.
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
				call, ok := n.(*ast.CallExpr)
				if !ok || !relayStarters[calleeName(call)] {
					return true
				}
				line := fset.Position(call.Pos()).Line
				switch {
				case !inKernel:
					out = append(out, fmt.Sprintf("%s:%d: %s calls %s outside the kernel: only startTasks may start the relay's runs", p, line, fd.Name.Name, calleeName(call)))
				case fd.Name.Name == calleeName(call):
					// a starter calling itself (recursion) is not a way in
				case !onlyFromStart(fd.Name.Name, map[string]bool{}):
					out = append(out, fmt.Sprintf("%s:%d: %s calls %s and is reachable other than through startTasks: the relay could start before the restore sweep committed", p, line, fd.Name.Name, calleeName(call)))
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
	cases := map[string]struct {
		files map[string][]byte
		want  string
	}{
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
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			probs := relayAfterSweepProblems(c.files)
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
