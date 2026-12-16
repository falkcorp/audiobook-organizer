// file: internal/arch/tasks_flip_dark_test.go
// guid: 7c41e2a9-3b58-4d06-9f17-5e2a8b0c6d93

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// The F5-18 switch commit turned the tasks flip on for good (tasks_flip.go).
// This file pins that state, so no later change can turn it back off quietly or
// switch core's executor apart from books' predicate:
//
//   - the predicate itself: tasksFlipOn's body is exactly `return true`, so no
//     constant, env var, flag or config read can make it false again;
//   - the kernel's switch: every non-test write of a TasksBoot field, by
//     assignment or composite-literal key, anywhere in the repository (root and
//     core), is one of the known writers: books' Options sets it from
//     tasksFlipOn(), core/app forwards opts.TasksBoot to the kernel, and the
//     hello example (its own binary) sets it true.
//     Anything else could switch core's executor apart from books' predicate.
//
// F3-07's rehearsal launcher (.claude/notes/pc-tools/rehearsal/launch.py) detects
// a tree carrying the F5-18 stack by `func tasksFlipOn(` in internal/books. A
// commit that removes or renames tasksFlipOn trips the "declares no" check below
// and must also move that marker in the same change.

const (
	tasksFlipFile      = "internal/books/tasks_flip.go"
	tasksFlipPredicate = "tasksFlipOn"
)

// tasksBootWriters are the non-test writes of a TasksBoot field that may
// exist: file -> the exact source of the value written.
//
// core/examples/hello is the third: a separate binary in core's own module that
// no books build links (core/ is not imported by the root module's main), and
// it serves core's tasks so that core.json and the api-client carry the task
// routes (F5-18 step 5). It cannot switch the books binary's executor.
//
// core/internal/cmd/coredoc is the fourth, for the same reason: core's own
// reference generator (12 SC6), a separate binary in core's module that boots
// core in process with every switch on over an in-memory store, reads its
// registries and exits. Nothing in it runs a task.
var tasksBootWriters = map[string]string{
	"internal/books/options.go":             "tasksFlipOn()",
	"core/app/app.go":                       "opts.TasksBoot",
	"core/examples/hello/cmd/hello/main.go": "true",
	"core/internal/cmd/coredoc/main.go":     "true",
}

// tasksFlipDarkProblems judges the non-test Go files of the repository (path
// relative to the repository root, slash-separated, to source).
func tasksFlipDarkProblems(files map[string][]byte) []string {
	var out []string
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	fset := token.NewFileSet()
	sawPredicate := false
	seenWriter := map[string]bool{}
	for _, p := range paths {
		src := files[p]
		f, err := parser.ParseFile(fset, p, src, parser.SkipObjectResolution)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: unparsable: %v", p, err))
			continue
		}
		if p == tasksFlipFile {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name != tasksFlipPredicate {
					continue
				}
				sawPredicate = true
				if !returnsTrue(fn) {
					out = append(out, fmt.Sprintf("%s:%d: %s is no longer exactly `return true`: the tasks flip is on for good since the F5-18 switch commit",
						p, fset.Position(fn.Pos()).Line, tasksFlipPredicate))
				}
			}
		}
		write := func(pos token.Pos, value ast.Expr) {
			line := fset.Position(pos).Line
			got := exprSource(fset, src, value)
			want, known := tasksBootWriters[p]
			if !known || got != want {
				out = append(out, fmt.Sprintf("%s:%d: writes TasksBoot from %q: the only writers are %v, so this could switch core's executor on apart from books' predicate",
					p, line, got, tasksBootWriters))
				return
			}
			seenWriter[p] = true
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok && id.Name == "TasksBoot" {
					write(n.Pos(), n.Value)
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "TasksBoot" {
						continue
					}
					if len(n.Rhs) == len(n.Lhs) {
						write(n.Pos(), n.Rhs[i])
					} else {
						out = append(out, fmt.Sprintf("%s:%d: writes TasksBoot from a multi-value assignment", p, fset.Position(n.Pos()).Line))
					}
				}
			}
			return true
		})
	}
	if !sawPredicate {
		out = append(out, tasksFlipFile+" declares no "+tasksFlipPredicate+": the on-for-good guard guards nothing")
	}
	for p := range tasksBootWriters {
		if !seenWriter[p] {
			out = append(out, fmt.Sprintf("%s no longer writes TasksBoot from %s: the forward this guard expects moved, so re-check that nothing else switches core's executor on", p, tasksBootWriters[p]))
		}
	}
	return out
}

// returnsTrue reports whether fn's body is exactly `return true`.
func returnsTrue(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	id, ok := ret.Results[0].(*ast.Ident)
	return ok && id.Name == "true"
}

func exprSource(fset *token.FileSet, src []byte, e ast.Expr) string {
	start, end := fset.Position(e.Pos()).Offset, fset.Position(e.End()).Offset
	if start < 0 || end > len(src) || start > end {
		return "?"
	}
	return string(src[start:end])
}

// TestTasksFlipIsOnForGood pins the two rules over the real tree.
func TestTasksFlipIsOnForGood(t *testing.T) {
	files := productionGoFiles(t)
	if probs := tasksFlipDarkProblems(files); len(probs) > 0 {
		t.Fatalf("the tasks flip's on-for-good guard found %d problem(s):\n%s", len(probs), strings.Join(probs, "\n"))
	}
	// The flip's gate also stands on the promise 32 cells (tasks_flip_promise32_test.go).
	requirePromise32Cells(t)
	// The list of cells is data in another file: deleting an entry together with
	// its cell would pass the check above. The count is pinned here, so the change
	// that removes a cell has to say so in the guard that stands in front of the
	// switch.
	if got := len(promise32Cells); got != promise32CellsPinned {
		t.Fatalf("the promise 32 list holds %d cells, this guard pins %d: a cell was added or removed without this pin", got, promise32CellsPinned)
	}
}

// promise32CellsPinned is how many cells tasks_flip_promise32_test.go lists.
// Raise it with the list when a cell is added; lowering it removes a cell from
// the gate and is the switch commit's decision, not a cleanup.
const promise32CellsPinned = 43

// TestTasksFlipGuard_CatchesEachBypass: the guard fails closed on each
// shipped way to turn the flip off or to switch core apart from it, so a change that loosens it is caught here.
func TestTasksFlipGuard_CatchesEachBypass(t *testing.T) {
	flip := func(body string) []byte {
		return []byte("package books\n\nimport \"os\"\n\nvar _ = os.Getenv\n\nfunc tasksFlipOn() bool { " + body + " }\n")
	}
	clean := map[string][]byte{
		tasksFlipFile:                           flip("return true"),
		"internal/books/options.go":             []byte("package books\nfunc o(ao *Options) { ao.TasksBoot = tasksFlipOn() }\n"),
		"core/app/app.go":                       []byte("package app\nfunc k(opts Options) Config { return Config{TasksBoot: opts.TasksBoot} }\n"),
		"core/examples/hello/cmd/hello/main.go": []byte("package main\nvar o = app.Options{TasksBoot: true}\n"),
		"core/internal/cmd/coredoc/main.go":     []byte("package main\nvar o = app.Options{TasksBoot: true}\n"),
	}
	with := func(path string, src []byte) map[string][]byte {
		m := map[string][]byte{}
		for k, v := range clean {
			m[k] = v
		}
		if src == nil {
			delete(m, path)
		} else {
			m[path] = src
		}
		return m
	}
	cases := map[string]struct {
		files map[string][]byte
		want  string // "" = clean; else a substring of a problem
	}{
		"the real shape is clean":         {files: clean},
		"the predicate returns false":     {files: with(tasksFlipFile, flip("return false")), want: "no longer exactly"},
		"the predicate reads an env var":  {files: with(tasksFlipFile, flip(`return os.Getenv("ABO_TASKS_FLIP") == ""`)), want: "no longer exactly"},
		"the predicate is gone":           {files: with(tasksFlipFile, []byte("package books\n")), want: "declares no"},
		"a shipped setter by assignment":  {files: with("cmd/serve.go", []byte("package cmd\nfunc f(opts *app.Options) { opts.TasksBoot = true }\n")), want: "cmd/serve.go:2: writes TasksBoot"},
		"a shipped setter by literal key": {files: with("cmd/serve.go", []byte("package cmd\nvar o = app.Options{TasksBoot: true}\n")), want: "cmd/serve.go:2: writes TasksBoot"},
		"books writes a constant":         {files: with("internal/books/options.go", []byte("package books\nfunc o(ao *Options) { ao.TasksBoot = true }\n")), want: "internal/books/options.go:2: writes TasksBoot"},
		"books stops forwarding":          {files: with("internal/books/options.go", []byte("package books\n")), want: "no longer writes TasksBoot"},
		"core/app forwards a constant":    {files: with("core/app/app.go", []byte("package app\nfunc k(opts Options) Config { return Config{TasksBoot: true} }\n")), want: "core/app/app.go:2: writes TasksBoot"},
		"hello reads a flag":              {files: with("core/examples/hello/cmd/hello/main.go", []byte("package main\nvar o = app.Options{TasksBoot: on}\n")), want: "core/examples/hello/cmd/hello/main.go:2: writes TasksBoot"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			probs := tasksFlipDarkProblems(c.files)
			if c.want == "" {
				if len(probs) != 0 {
					t.Fatalf("clean tree flagged: %v", probs)
				}
				return
			}
			if !slices.ContainsFunc(probs, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("problems %v, want one containing %q", probs, c.want)
			}
		})
	}
}
