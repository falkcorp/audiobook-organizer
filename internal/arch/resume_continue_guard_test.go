// file: internal/arch/resume_continue_guard_test.go
// guid: 87f31afd-8f18-4eed-8095-a44c9e9c30bf

package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// continueTask is one tasks.TaskSpec literal whose Common says ResumeContinue,
// with what the scan could tell about its Run function.
type continueTask struct {
	File       string // path relative to the package directory
	Func       string // the function that builds the definition
	Line       int
	Resolved   bool // the Run: expression was traced to a body in this package
	Checkpoint bool // that body, or a same-package function it reaches, calls .Checkpoint(
}

// pkgFuncs indexes every function and method body of a package by bare name.
// A method and a function that share a name share an entry, which makes the
// reachability walk over-approximate (it may follow a same-named sibling); the
// guard prefers that to missing a Checkpoint call behind a method value.
type pkgFuncs map[string][]ast.Node

func indexFuncs(files []*ast.File) pkgFuncs {
	idx := pkgFuncs{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				idx[fn.Name.Name] = append(idx[fn.Name.Name], fn.Body)
			}
		}
	}
	return idx
}

// reachesCheckpoint reports whether root calls (or passes as a value) a
// .Checkpoint method, or
// names a same-package function or method whose body (transitively) does.
// Naming is enough to follow: a method value handed to a helper
// (p.runBatch passed to a runner) is as good as a call.
func reachesCheckpoint(root ast.Node, idx pkgFuncs) bool {
	seen := map[string]bool{}
	var walk func(n ast.Node) bool
	walk = func(n ast.Node) bool {
		found := false
		ast.Inspect(n, func(c ast.Node) bool {
			if found {
				return false
			}
			switch x := c.(type) {
			case *ast.CallExpr:
				// A read of a stored checkpoint (records.Checkpoint(ctx, id,
				// name)) saves nothing: look only at what it is called on and
				// with. The writer takes one argument, the state.
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Checkpoint" && len(x.Args) != 1 {
					found = walk(sel.X) || slices.ContainsFunc(x.Args, func(a ast.Expr) bool { return walk(a) })
					return false
				}
			case *ast.SelectorExpr:
				// A call (reporter.Checkpoint(s)) or a method value handed to a
				// helper (submit(..., reporter.Checkpoint)); both persist state.
				if x.Sel.Name == "Checkpoint" {
					found = true
					return false
				}
				found = follow(x.Sel.Name, idx, seen, walk)
			case *ast.Ident:
				found = follow(x.Name, idx, seen, walk)
			}
			return !found
		})
		return found
	}
	return walk(root)
}

func follow(name string, idx pkgFuncs, seen map[string]bool, walk func(ast.Node) bool) bool {
	if seen[name] {
		return false
	}
	bodies, ok := idx[name]
	if !ok {
		return false
	}
	seen[name] = true
	return slices.ContainsFunc(bodies, walk)
}

// runBody resolves a Run: expression to the node to scan: a function literal,
// or the declaration named by an identifier (run) or selector (p.run).
func runBody(e ast.Expr, idx pkgFuncs) (ast.Node, bool) {
	switch x := e.(type) {
	case *ast.FuncLit:
		return x.Body, true
	case *ast.Ident:
		return named(x.Name, idx)
	case *ast.SelectorExpr:
		return named(x.Sel.Name, idx)
	}
	return nil, false
}

func named(name string, idx pkgFuncs) (ast.Node, bool) {
	bodies := idx[name]
	if len(bodies) == 0 {
		return nil, false
	}
	// Wrap several same-named bodies in one block so they are scanned together.
	return &ast.BlockStmt{List: stmtsOf(bodies)}, true
}

func stmtsOf(bodies []ast.Node) []ast.Stmt {
	var out []ast.Stmt
	for _, b := range bodies {
		out = append(out, b.(*ast.BlockStmt))
	}
	return out
}

// scanContinueTasks parses the named non-test files of one package directory and
// returns every TaskSpec literal built by a function that says ResumeContinue,
// itself or through a same-package helper whose name ends in Common (the
// kinds that share their settings). Batch and Fixer specs are not tasks: the
// executor's chunk ledger is their checkpoint.
func scanContinueTasks(t *testing.T, dir string, names []string) []continueTask {
	t.Helper()
	fset := token.NewFileSet()
	var files []*ast.File
	for _, n := range names {
		path := filepath.Join(dir, n)
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files = append(files, f)
	}
	idx := indexFuncs(files)
	var out []continueTask
	for i, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !saysContinue(fn.Body, idx) {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isTaskSpec(lit.Type) {
					return true
				}
				c := continueTask{File: names[i], Func: fn.Name.Name, Line: fset.Position(lit.Pos()).Line}
				for _, el := range lit.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Run" {
						continue
					}
					if body, ok := runBody(kv.Value, idx); ok {
						c.Resolved = true
						c.Checkpoint = reachesCheckpoint(body, idx)
					}
				}
				out = append(out, c)
				return true
			})
		}
	}
	return out
}

// isTaskSpec is whether a literal's type is tasks.TaskSpec, with or without its
// type arguments.
func isTaskSpec(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.IndexListExpr:
		return isTaskSpec(x.X)
	case *ast.IndexExpr:
		return isTaskSpec(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name == "TaskSpec"
	case *ast.Ident:
		return x.Name == "TaskSpec"
	}
	return false
}

// saysContinue is whether body names ResumeContinue, itself or in a
// same-package function it names whose name ends in Common.
func saysContinue(body ast.Node, idx pkgFuncs) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || found {
			return !found
		}
		found = id.Name == "ResumeContinue" ||
			strings.HasSuffix(id.Name, "Common") && slices.ContainsFunc(idx[id.Name], func(b ast.Node) bool {
				return saysContinue(b, nil)
			})
		return !found
	})
	return found
}

// continueWithoutCheckpoint lists the ResumeContinue tasks that restart from
// zero by design, each with the reason it is safe. A ResumeContinue task with no
// Checkpoint is not automatically wrong: its resume anchor can be state the run
// itself drains (a dirty set, a per-row "done" marker, the run's own result
// ledger), so re-entering Run from the top does only the work still owed. What
// it must never be is an accident, which is what #3223 found eight times: a job
// assumed to resume that silently started over because nobody checked. Adding
// an entry here is that check; write down WHY a from-zero restart does no
// repeated, paid or destructive work.
//
// Keyed by "<package dir>/<file>.go <function>"; a stale key (the task is gone,
// or now checkpoints) fails the test so this list cannot rot.
var continueWithoutCheckpoint = map[string]string{}

// TestResumeContinueTasksCheckpoint: every native task (tasks.TaskSpec) whose
// settings say ResumeContinue has a Run that reaches a Checkpoint call, or is
// named in continueWithoutCheckpoint with the reason a restart from zero is safe.
//
// It is a static scan of the functions that build the definitions, not a walk of
// the registry, so it needs no running app. It does not see a Common assembled
// outside the building function or a *Common helper, or a Run that is not a
// function literal, a plain identifier or a p.method selector; an unresolvable
// Run is reported rather than passed. Core's typed guard
// (guards.ResumeContinueCheckpoints) cannot replace it yet: it does not read a
// Common that passes through a schedule helper (t7Common, t6g3Common).
func TestResumeContinueTasksCheckpoint(t *testing.T) {
	root := repoRoot(t)
	pkgs := listPackages(t, root)
	if len(pkgs) < minModulePackages {
		t.Fatalf("the loader is broken, not the code: loaded %d module packages, want at least %d", len(pkgs),
			minModulePackages)
	}
	used := map[string]bool{}
	total, checkpointing := 0, 0
	for _, p := range pkgs {
		dir, ok := rel(p.ImportPath)
		if !ok {
			continue
		}
		for _, d := range scanContinueTasks(t, p.Dir, p.GoFiles) {
			total++
			key := dir + "/" + d.File + " " + d.Func
			_, listed := continueWithoutCheckpoint[key]
			if d.Checkpoint {
				checkpointing++
				if listed {
					t.Errorf("%s:%d (%s) now checkpoints; delete its continueWithoutCheckpoint entry", dir+"/"+d.File,
						d.Line, d.Func)
				}
				continue
			}
			if listed {
				used[key] = true
				continue
			}
			why := "its Run reaches no .Checkpoint call"
			if !d.Resolved {
				why = "its Run could not be traced to a function in this package"
			}
			t.Errorf("%s:%d (%s) says ResumeContinue but %s, so a restart starts from zero. Checkpoint the work "+
				"that is done (rc.Checkpoint), switch to ResumeFromZero or ResumeDrop, or, if a "+
				"from-zero restart is provably safe, add %q to continueWithoutCheckpoint with the reason "+
				"(see #3223)", dir+"/"+d.File, d.Line, d.Func, why, key)
		}
	}
	// A scan that finds nothing proves nothing.
	if total < 20 || checkpointing < 10 {
		t.Fatalf("the scan is broken, not the code: found %d ResumeContinue tasks, %d of them checkpointing; want at "+
			"least 20 and 10", total, checkpointing)
	}
	t.Logf("%d ResumeContinue tasks, %d checkpoint", total, checkpointing)
	for key := range continueWithoutCheckpoint {
		if !used[key] {
			t.Errorf("continueWithoutCheckpoint has a stale entry %q: no ResumeContinue task matches it", key)
		}
	}
}

// TestResumeContinueScanReadsTasks: the scanner on a scratch package. Five
// ResumeContinue tasks (a checkpointing func literal, a checkpoint one helper
// deep behind a method value and a shared Common helper, a Checkpoint method
// value passed on, one that never checkpoints, one whose Run it cannot trace),
// and a ResumeFromZero task that must not be reported.
func TestResumeContinueScanReadsTasks(t *testing.T) {
	dir := t.TempDir()
	src := `package p

func (P) lit() any {
	c := tasks.Common{Resume: tasks.ResumeContinue}
	return tasks.Task("k", tasks.TaskSpec[A, B]{Common: c, Run: func(rc *RC, a A) (B, error) { return B{}, rc.Checkpoint(1) }})
}
func deep() any  { return tasks.Task("k", tasks.TaskSpec[A, B]{Common: sharedCommon(), Run: P{}.runDeep}) }
func value() any { return tasks.Task("k", tasks.TaskSpec[A, B]{Common: tasks.Common{Resume: tasks.ResumeContinue}, Run: runValue}) }
func none() any  { return tasks.Task("k", tasks.TaskSpec[A, B]{Common: sharedCommon(), Run: runNone}) }
func ext(run F) any { return tasks.Task("k", tasks.TaskSpec[A, B]{Common: sharedCommon(), Run: run}) }
func zero() any  { return tasks.Task("k", tasks.TaskSpec[A, B]{Common: tasks.Common{Resume: tasks.ResumeFromZero}, Run: runNone}) }

func sharedCommon() tasks.Common { return tasks.Common{Resume: tasks.ResumeContinue} }

func (P) runDeep(rc *RC, a A) (B, error) { return B{}, helper(rc) }
func helper(rc *RC) error                { return rc.Checkpoint(2) }
func runValue(rc *RC, a A) (B, error)    { return B{}, submit(rc.Checkpoint) }
func submit(f func(any) error) error     { return f(3) }
func runNone(rc *RC, a A) (B, error)     { return B{}, nil }
`
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	got := map[string][2]bool{}
	for _, d := range scanContinueTasks(t, dir, []string{"p.go"}) {
		got[d.Func] = [2]bool{d.Resolved, d.Checkpoint}
	}
	want := map[string][2]bool{ // resolved, checkpoint
		"lit": {true, true}, "deep": {true, true}, "value": {true, true}, "none": {true, false}, "ext": {false, false},
	}
	if !maps.Equal(got, want) {
		t.Errorf("resolved/checkpoint by function = %v, want %v", got, want)
	}
}
