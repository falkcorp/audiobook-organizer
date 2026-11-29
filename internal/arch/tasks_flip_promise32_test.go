// file: internal/arch/tasks_flip_promise32_test.go
// version: 0.1.0
// guid: e9a3c705-1d48-4b62-a7f0-3c58b2d6e914
// last-edited: 2026-11-28

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// F5-18 promise 32: after a restore, no run that was not terminal resumes on the
// stored record's Actor or Origin. The cells that prove it are what the tasks
// flip's gate stands on: a build whose tasks switch is on (the predicate this
// package pins dark in tasks_flip_dark_test.go) is only correct if every cell
// below exists, runs and asserts. The switch commit edits the predicate and the
// dark guard in one change; it cannot do it with a cell deleted, renamed, moved
// to a file this guard does not name, skipped, short-circuited or emptied
// without this test failing in the same run.

// promise32Cell is one cell the flip depends on.
type promise32Cell struct {
	file string // slash-separated, relative to the repository root
	name string // the Test function
	why  string // the coordinator condition it proves
}

var promise32Cells = []promise32Cell{
	{"core/kernel/promise32_boot_test.go", "TestPromise32_NothingDispatchesBeforeTheSweep", "2 (partial: no outbox ROW, the relay is not wired at this base): the sweep runs before the dispatcher, a schedule fire and a restored queued run of any origin"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_PersonRunsAreInterruptedVisiblyAndRestartably", "3: person-started runs are visible, restartable, reasoned and counted"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_ARestoredAwaitingDecisionRunIsNotApprovable", "6: a restored awaiting_decision run is not approvable on its stored plan"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_EveryResumePolicyIsEndedAcrossARestore", "one kind per Resume policy (Continue, FromZero, Ask, Drop), person and system origin: the sweep is kind-blind"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_EveryKindIsEndedAcrossARestore", "every kind the tasks switch registers in core (8 at this base), person and system origin each; kinds outside core rest on the sweep never reading Kind"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_APlainRestartStillResumesItsRuns", "the control: only a restore sweeps"},
	{"core/kernel/promise32_crash_test.go", "TestPromise32_TheSweepSurvivesACrashAroundTheRestoreMarker", "1: a crash before or after the sweep re-runs it, nothing dispatching between"},
	{"core/kernel/promise32_archive_test.go", "TestPromise32_AForgedArchiveDispatchesNothing", "4: the real archive writer and reader, forged origin and actor"},
	{"core/tasks/importer_origin_test.go", "TestNativeImporter_RefusesAnOrigin", "5: the cutover importer's refusal is unchanged"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_ClassifiesByStoredOriginAndActor", "the sweep's classification and idempotence"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_AnUndecodableRowIsCountedNotFatal", "the sweep's pin on the codec's error text"},
}

// promise32Problems judges each required cell in files (path relative to the
// repository root, slash-separated, to source).
func promise32Problems(files map[string][]byte, cells []promise32Cell) []string {
	var out []string
	for _, c := range cells {
		src, ok := files[c.file]
		if !ok {
			out = append(out, fmt.Sprintf("%s is missing: promise 32 cell %s (%s) cannot exist", c.file, c.name, c.why))
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, c.file, src, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			out = append(out, fmt.Sprintf("%s: unparsable: %v", c.file, err))
			continue
		}
		if constrained(f) {
			out = append(out, fmt.Sprintf("%s carries a build constraint: cell %s may not be compiled by the gate that runs it", c.file, c.name))
		}
		var fn *ast.FuncDecl
		for _, d := range f.Decls {
			if d, ok := d.(*ast.FuncDecl); ok && d.Recv == nil && d.Name.Name == c.name {
				fn = d
			}
		}
		if fn == nil {
			out = append(out, fmt.Sprintf("%s declares no %s: promise 32 cell deleted or renamed (%s)", c.file, c.name, c.why))
			continue
		}
		if !takesTestingT(fn) {
			out = append(out, fmt.Sprintf("%s:%d: %s is not func(t *testing.T): the go tool will not run it", c.file, fset.Position(fn.Pos()).Line, c.name))
		}
		if fn.Body == nil {
			out = append(out, fmt.Sprintf("%s:%d: %s has no body", c.file, fset.Position(fn.Pos()).Line, c.name))
			continue
		}
		asserts := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			line := fset.Position(call.Pos()).Line
			switch sel.Sel.Name {
			case "Skip", "Skipf", "SkipNow":
				out = append(out, fmt.Sprintf("%s:%d: %s calls %s: a skipped promise 32 cell proves nothing", c.file, line, c.name, sel.Sel.Name))
			case "Short":
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "testing" {
					out = append(out, fmt.Sprintf("%s:%d: %s reads testing.Short: a gate that runs -short would skip it", c.file, line, c.name))
				}
			case "Fatal", "Fatalf", "Error", "Errorf", "Run", "FailNow", "Fail":
				asserts = true
			}
			return true
		})
		for _, st := range fn.Body.List {
			if _, ok := st.(*ast.ReturnStmt); ok {
				out = append(out, fmt.Sprintf("%s:%d: %s returns before its end: what follows never runs", c.file, fset.Position(st.Pos()).Line, c.name))
			}
		}
		if !asserts {
			out = append(out, fmt.Sprintf("%s:%d: %s never fails (no Fatal, Error or Run call): it cannot catch a regression", c.file, fset.Position(fn.Pos()).Line, c.name))
		}
	}
	return out
}

// constrained reports whether f has a //go:build or // +build line.
func constrained(f *ast.File) bool {
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//go:build") || strings.HasPrefix(c.Text, "// +build") {
				return true
			}
		}
	}
	return false
}

// takesTestingT reports whether fn is declared func(t *testing.T) (the receiver
// parameter may have any name).
func takesTestingT(fn *ast.FuncDecl) bool {
	ps := fn.Type.Params.List
	if len(ps) != 1 || len(ps[0].Names) > 1 {
		return false
	}
	star, ok := ps[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && sel.Sel.Name == "T"
}

// TestTasksFlipRequiresPromise32Cells pins the cells over the real tree.
func TestTasksFlipRequiresPromise32Cells(t *testing.T) {
	requirePromise32Cells(t)
}

// requirePromise32Cells fails t when a promise 32 cell of the real tree is
// missing, renamed, skipped, short-circuited or empty. The dark guard
// (TestTasksFlipIsDarkBeforeTheSwitch) calls it too, so the test that stands
// between a build and the tasks flip cannot pass without the cells.
func requirePromise32Cells(t *testing.T) {
	t.Helper()
	root := repoRoot(t)
	files := map[string][]byte{}
	for _, c := range promise32Cells {
		if _, done := files[c.file]; done {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(c.file)))
		if err == nil {
			files[c.file] = b
		}
	}
	if probs := promise32Problems(files, promise32Cells); len(probs) > 0 {
		t.Fatalf("the tasks flip's promise 32 gate found %d problem(s):\n%s", len(probs), strings.Join(probs, "\n"))
	}
}

// TestPromise32Guard_CatchesEachWayToRemoveACell: the guard fails closed when a
// cell is deleted, renamed, moved out of its file, skipped, short-circuited,
// gated on -short, build-constrained, emptied of assertions or no longer a test.
func TestPromise32Guard_CatchesEachWayToRemoveACell(t *testing.T) {
	const path = "core/kernel/promise32_demo_test.go"
	cell := []promise32Cell{{path, "TestPromise32_Demo", "a demo"}}
	file := func(header, body string) map[string][]byte {
		return map[string][]byte{path: []byte(header + "package kernel\n\nimport \"testing\"\n\nvar _ = testing.Short\n\n" + body)}
	}
	good := "func TestPromise32_Demo(t *testing.T) {\n\tif 1 > 2 {\n\t\tt.Fatal(\"x\")\n\t}\n}\n"
	cases := map[string]struct {
		files map[string][]byte
		want  string // "" = clean
	}{
		"the real shape is clean":     {files: file("", good)},
		"the file is gone":            {files: map[string][]byte{}, want: "is missing"},
		"the cell is deleted":         {files: file("", "func helper() {}\n"), want: "declares no TestPromise32_Demo"},
		"the cell is renamed":         {files: file("", strings.Replace(good, "TestPromise32_Demo", "TestPromise32_Other", 1)), want: "declares no TestPromise32_Demo"},
		"t.Skip":                      {files: file("", strings.Replace(good, "if 1", "t.Skip(\"later\")\n\tif 1", 1)), want: "calls Skip"},
		"t.Skipf":                     {files: file("", strings.Replace(good, "if 1", "t.Skipf(\"later\")\n\tif 1", 1)), want: "calls Skipf"},
		"t.SkipNow in a subtest":      {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { t.SkipNow() })\n}\n"), want: "calls SkipNow"},
		"an early return":             {files: file("", strings.Replace(good, "if 1", "return\n\tif 1", 1)), want: "returns before its end"},
		"gated on testing.Short":      {files: file("", strings.Replace(good, "if 1", "if testing.Short() {\n\t\treturn\n\t}\n\tif 1", 1)), want: "testing.Short"},
		"a build constraint":          {files: file("//go:build never\n\n", good), want: "build constraint"},
		"no assertion":                {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\t_ = t\n}\n"), want: "never fails"},
		"no longer a test signature":  {files: file("", "func TestPromise32_Demo(t *testing.B) {\n\tt.Fatal(\"x\")\n}\n"), want: "not func(t *testing.T)"},
		"a method of the same name":   {files: file("", "type s struct{}\n\nfunc (s) TestPromise32_Demo(t *testing.T) { t.Fatal(\"x\") }\n"), want: "declares no TestPromise32_Demo"},
		"a subtest that fails counts": {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { t.Errorf(\"x\") })\n}\n")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			probs := promise32Problems(c.files, cell)
			if c.want == "" {
				if len(probs) != 0 {
					t.Fatalf("clean file flagged: %v", probs)
				}
				return
			}
			if !slices.ContainsFunc(probs, func(p string) bool { return strings.Contains(p, c.want) }) {
				t.Fatalf("problems %v, want one containing %q", probs, c.want)
			}
		})
	}
}
