// file: internal/arch/tasks_flip_promise32_test.go
// version: 0.1.1
// guid: e9a3c705-1d48-4b62-a7f0-3c58b2d6e914
// last-edited: 2026-12-07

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
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_AnUndecodableRowIsCountedNotFatal", "an undecodable row is counted and left, not fatal (tasks.ErrRunMalformed)"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_AStorageFailureIsFatal", "a storage failure of the listing or a read stops the sweep: the boot does not serve"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_ARowThatCannotBeRewrittenIsCountedNotFatal", "S1: a row naming another run, no kind or a key that is no run key is counted, not fatal"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_ForgedIndexEntriesAreReconciledFromTheRows", "S2: forged queue and index entries are rebuilt from the rows"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_AStoreTheRealWriterBuiltNeedsNoReconcile", "S2: the sweep's index derivation agrees with the store's own"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_AKindOutsideTheGrammarNamesNoCountFamily", "N1: only a kind that parses names a count family"},
	{"core/internal/executor/restore_sweep_test.go", "TestSweepRestoredRuns_RetiresEveryUndecidedPlan", "R2/S4: every undecided plan is retired with the restore reason"},
	{"core/internal/executor/restore_sweep_test.go", "TestApprove_APlanTheRestoreSweptIsRefusedWithItsReason", "R2/S4: approving a plan the restore retired is refused with its reason"},
	{"core/internal/executor/restore_sweep_test.go", "TestCheckPlan_ARecordFinishedInTheFutureIsRefused", "S4: a plan finished in the future is refused"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestApprove_ARowPlantedUnderAnotherKeyIsNotApprovable", "(a): a row planted under another key is refused by every reader and cannot be approved"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestCheckPlan_ARecordThatNamesAnotherRunIsRefused", "(a): checkPlan refuses a record that is not the plan it asked for"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_APlanWhoseDecisionCannotBeReadIsCountedAndRefused", "(b): a plan whose event pages do not decode is counted and left, and the executor's own read refuses its approval"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_AZeroFinishPlanIsRetiredByItsEventAlone", "(b) refined: a plan whose row the store refuses to rewrite is ended by its reject event alone, and the boot serves"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_ARefusedRowWriteLeavesTheApprovalRefusedByTheReject", "(b) refined: the approval of a plan retired by its event alone is refused with ErrPlanRejected and the restore's reason"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_AKeyBelowTheRunRowsIsNeverSweptAsARun", "(a): a key below the run rows (run/<id>/<id>, run/<x>/<id>) is counted and left, never swept as a run, and the sweep succeeds"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_TheBootFailsClosedWhenAnUndecidedPlanCannotBeRetired", "(b) refined: an undecided plan whose retirement the store refuses fails the sweep, so the boot does not serve"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_AnUnknownStateIsEndedNotRefused", "(b): a row in an unknown state is ended"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_ACollidingEventSeqKeepsTheRunsHistory", "(b): a counter behind the events overwrites none of them"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_AStorageErrorOnAWriteIsStillFatal", "(b): a storage error on a write is still fatal"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_ANonTerminalRowWithUndecodablePagesIsInert", "(b) refined: a run in flight whose event pages do not read is ended by the row write and cannot be dispatched, resumed, decided or approved"},
	{"core/internal/executor/restore_sweep_refusals_test.go", "TestSweepRestoredRuns_TheBootFailsClosedWhenARunCannotBeNeutralised", "(b) refined: when no write can end a run in flight the boot fails closed"},
	{"core/kernel/promise32_archive_test.go", "TestPromise32_AnArchivedPlanIsNotApprovableAfterARestore", "R2: through the real archive path, a plan taken before a restore is not approvable after it"},
	{"core/kernel/promise32_archive_test.go", "TestPromise32_ForgedQueueEntriesInAnArchiveDoNotStarveARealRun", "S2: through the real archive path, forged queue entries do not starve a real run"},
	{"core/tasks/native_internal_test.go", "TestDecodeRun_ARowUnderAnotherRunsKeyIsMalformed", "(a): the reader refuses a row that names another run"},
	{"core/internal/taskstore/reconcile_test.go", "TestReconcileIndexes_AnIndexTheWritersBuiltNeedsNothing", "S2: reconcile changes nothing on a store the real writer built"},
	{"core/internal/taskstore/reconcile_test.go", "TestReconcileIndexes_RemovesWhatNoRowJustifiesAndWritesWhatARowDerives", "S2: reconcile removes the unjustified and writes the derived"},
	{"core/internal/taskstore/reconcile_test.go", "TestReconcileIndexes_TheLastCommitIsAlwaysTheSyncedOne", "S2: the reconcile's last commit is always the synced one, whatever the number of writes"},
	{"core/internal/executor/restore_sweep_tally_test.go", "TestSweepRestoredRuns_AReRunReportsTheFirstCallsCounts", "B3/R3: a re-run reports the first call's counts, overall, per kind and for the index reconcile"},
	{"core/internal/executor/restore_sweep_tally_test.go", "TestSweepRestoredRuns_ACrashMidSweepStillReportsTheTrueTotals", "B3/R3: a sweep that dies midway and runs again reports every run exactly once"},
	{"core/internal/executor/restore_sweep_tally_test.go", "TestSweepRestoredRuns_AnotherRestoresTallyIsNotThisRestoresCounts", "B3/R3: another restore's, or an archive's, tally is neither counted nor kept"},
	{"core/internal/executor/restore_sweep_tally_test.go", "TestSweepRestoredRuns_AnEmptyRunKeyKeepsNoTally", "B3/R3: with no run key nothing is tallied and the counts are the call's own"},
	{"core/kernel/promise32_boot_test.go", "TestPromise32_ASecondRestoreReportsOnlyItsOwnCounts", "a second restore's counts are its own: the tally is kept under the restore's key"},
	{"internal/arch/relay_after_sweep_test.go", "TestRelayStartsOnlyAfterTheRestoreSweep", "row 35: no outbox relay starter and no dispatch root can run before the restore sweep"},
}

// promise32Problems judges each required cell in files (path relative to the
// repository root, slash-separated, to source).
func promise32Problems(files map[string][]byte, cells []promise32Cell) []string {
	var out []string
	fileProblemsSeen := map[string]bool{} // a file's own findings are reported once, not per cell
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
		// A return or a goto anywhere in the cell's own statements (not in a
		// function literal, which is a closure's) can end it before what follows
		// runs, however deep in an if or a loop it sits.
		walkOwn(fn.Body, func(n ast.Node) {
			switch n := n.(type) {
			case *ast.ReturnStmt:
				out = append(out, fmt.Sprintf("%s:%d: %s returns before its end: what follows never runs", c.file, fset.Position(n.Pos()).Line, c.name))
			case *ast.BranchStmt:
				if n.Tok == token.GOTO {
					out = append(out, fmt.Sprintf("%s:%d: %s uses goto: what it jumps over never runs", c.file, fset.Position(n.Pos()).Line, c.name))
				}
			}
		})
		asserts := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && isAssertion(call) {
				asserts = true
			}
			return true
		})
		out = append(out, subtestProblems(fset, c, fn)...)
		if !fileProblemsSeen[c.file] {
			fileProblemsSeen[c.file] = true
			out = append(out, fileProblems(fset, c.file, f)...)
		}
		if !asserts {
			out = append(out, fmt.Sprintf("%s:%d: %s never fails (no Fatal, Error or Run call): it cannot catch a regression", c.file, fset.Position(fn.Pos()).Line, c.name))
		}
	}
	return out
}

// walkOwn calls visit for every node under root that is not inside a function
// literal.
func walkOwn(root ast.Node, visit func(ast.Node)) {
	ast.Inspect(root, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		visit(n)
		return true
	})
}

// isAssertion reports whether call is a method call that fails a test.
func isAssertion(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Fatal", "Fatalf", "Error", "Errorf", "FailNow", "Fail":
		return true
	}
	return false
}

// testingParam returns the name of lit's *testing.T parameter, or "".
func testingParam(lit *ast.FuncLit) string {
	for _, p := range lit.Type.Params.List {
		star, ok := p.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "T" && len(p.Names) == 1 {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "testing" {
				return p.Names[0].Name
			}
		}
	}
	return ""
}

// subtestProblems judges every t.Run in the cell: its body must be a function
// literal that asserts (Fatal, Error, ...) or hands its t to a helper that
// can, since an empty or t-ignoring closure passes whatever the code does.
func subtestProblems(fset *token.FileSet, c promise32Cell, fn *ast.FuncDecl) []string {
	var out []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Run" {
			return true
		}
		line := fset.Position(call.Pos()).Line
		lit, ok := call.Args[1].(*ast.FuncLit)
		if !ok {
			out = append(out, fmt.Sprintf("%s:%d: %s: a t.Run body that is not a function literal cannot be checked for assertions", c.file, line, c.name))
			return true
		}
		tname := testingParam(lit)
		if tname == "" {
			return true // not a testing.T Run (some other Run method)
		}
		judged := false
		ast.Inspect(lit.Body, func(m ast.Node) bool {
			inner, ok := m.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isAssertion(inner) {
				judged = true
			}
			for _, a := range inner.Args {
				if id, ok := a.(*ast.Ident); ok && id.Name == tname {
					judged = true // t handed to a helper that can fail it
				}
			}
			return true
		})
		if !judged {
			out = append(out, fmt.Sprintf("%s:%d: %s: a t.Run closure neither asserts nor passes %s to a helper: it cannot fail", c.file, line, c.name, tname))
		}
		return true
	})
	return out
}

// fileProblems flags what in a cell's file can make a cell prove nothing
// without the cell's own body showing it: a Skip call anywhere (a helper the
// cell calls can skip it), and a testing.Short read anywhere (a helper can gate
// on it).
func fileProblems(fset *token.FileSet, file string, f *ast.File) []string {
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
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
			out = append(out, fmt.Sprintf("%s:%d: calls %s: a skipped promise 32 cell proves nothing, and a helper in a cell's file can skip it", file, line, sel.Sel.Name))
		case "Short":
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "testing" {
				out = append(out, fmt.Sprintf("%s:%d: reads testing.Short: a gate that runs -short would skip what depends on it", file, line))
			}
		}
		return true
	})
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
// shortCall is the -short read the guard's synthetic cells contain, spelled in
// two parts: scripts/ci/fixture_test_packages.py selects every package whose
// test files hold that call literally, and a literal here put all of
// internal/arch in the no -short fixture shards (1270 s under -race).
const shortCall = "testing." + "Short()"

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
		"the real shape is clean":                  {files: file("", good)},
		"the file is gone":                         {files: map[string][]byte{}, want: "is missing"},
		"the cell is deleted":                      {files: file("", "func helper() {}\n"), want: "declares no TestPromise32_Demo"},
		"the cell is renamed":                      {files: file("", strings.Replace(good, "TestPromise32_Demo", "TestPromise32_Other", 1)), want: "declares no TestPromise32_Demo"},
		"t.Skip":                                   {files: file("", strings.Replace(good, "if 1", "t.Skip(\"later\")\n\tif 1", 1)), want: "calls Skip"},
		"t.Skipf":                                  {files: file("", strings.Replace(good, "if 1", "t.Skipf(\"later\")\n\tif 1", 1)), want: "calls Skipf"},
		"t.SkipNow in a subtest":                   {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { t.SkipNow() })\n}\n"), want: "calls SkipNow"},
		"an early return":                          {files: file("", strings.Replace(good, "if 1", "return\n\tif 1", 1)), want: "returns before its end"},
		"gated on testing.Short":                   {files: file("", strings.Replace(good, "if 1", "if "+shortCall+" {\n\t\treturn\n\t}\n\tif 1", 1)), want: "testing.Short"},
		"a build constraint":                       {files: file("//go:build never\n\n", good), want: "build constraint"},
		"no assertion":                             {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\t_ = t\n}\n"), want: "never fails"},
		"no longer a test signature":               {files: file("", "func TestPromise32_Demo(t *testing.B) {\n\tt.Fatal(\"x\")\n}\n"), want: "not func(t *testing.T)"},
		"a method of the same name":                {files: file("", "type s struct{}\n\nfunc (s) TestPromise32_Demo(t *testing.T) { t.Fatal(\"x\") }\n"), want: "declares no TestPromise32_Demo"},
		"a return inside an if":                    {files: file("", strings.Replace(good, "if 1 > 2 {\n\t\tt.Fatal(\"x\")", "if 1 > 2 {\n\t\treturn\n\t}\n\tif 2 > 3 {\n\t\tt.Fatal(\"x\")", 1)), want: "returns before its end"},
		"a return inside a loop":                   {files: file("", strings.Replace(good, "if 1", "for range 3 {\n\t\treturn\n\t}\n\tif 1", 1)), want: "returns before its end"},
		"a goto":                                   {files: file("", strings.Replace(good, "if 1", "goto end\n\tif 1", 1)+"\nfunc init() {}\n"), want: "uses goto"},
		"a skip in a helper of the file":           {files: file("", good+"\nfunc helper(t *testing.T) {\n\tt.Skip(\"later\")\n}\n"), want: "calls Skip"},
		"testing.Short in a helper":                {files: file("", good+"\nfunc helper() bool { return "+shortCall+" }\n"), want: "reads testing.Short"},
		"an empty t.Run closure":                   {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) {})\n\tt.Fatal(\"x\")\n}\n"), want: "cannot fail"},
		"a t.Run closure that ignores t":           {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { _ = 1 })\n\tt.Fatal(\"x\")\n}\n"), want: "cannot fail"},
		"a t.Run closure that hands t to a helper": {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { check(t) })\n\tt.Fatal(\"x\")\n}\n\nfunc check(t *testing.T) { t.Helper() }\n")},
		"a t.Run body that is a named func":        {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", sub)\n\tt.Fatal(\"x\")\n}\n\nfunc sub(t *testing.T) {}\n"), want: "not a function literal"},
		"a return in a closure is the closure's":   {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tf := func() int { return 1 }\n\t_ = f\n\tt.Fatal(\"x\")\n}\n")},
		"a subtest that fails counts":              {files: file("", "func TestPromise32_Demo(t *testing.T) {\n\tt.Run(\"a\", func(t *testing.T) { t.Errorf(\"x\") })\n}\n")},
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
