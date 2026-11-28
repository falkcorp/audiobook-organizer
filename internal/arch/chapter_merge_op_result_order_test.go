// file: internal/arch/chapter_merge_op_result_order_test.go
// version: 0.1.0
// guid: c84a02f7-6d19-4b3e-a5e0-39b17d4c8f26
// last-edited: 2026-11-28

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// Ordering promise #28 (F5-18): merge-chapter-groups stops writing op_result:
// rows BEFORE the tasks flip can be on. Under the flip books' claim on the
// family is retired, so every group's audit write is refused AFTER its merge
// committed and the job reports "audit record not written" on every merged
// group. "Lands before the flip" is this test, not a commit message: it FAILS
// when the flip predicate is anything but the dark form while the merge job
// still has an op_result site (found in the code, and listed in the guard).

const (
	chapterMergeFile    = "internal/maintenance/jobs/merge_chapter_groups.go"
	chapterMergeWriter  = chapterMergeFile + ":mergeChapterGroupsJob.applyOne"
	tasksFlipPredicate  = "tasksFlipOn"
	tasksFlipBackingVar = "tasksFlip"
)

// tasksFlipPredicateIsDark reports whether the flip predicate in src is exactly
// `func tasksFlipOn() bool { return tasksFlip.Load() }`, the form that is off in
// every shipped configuration until the switch commit edits it. Anything else
// (a constant, a config read, a second condition) counts as "can be on", and
// so does a missing predicate: the cell cannot prove the flip is dark.
func tasksFlipPredicateIsDark(src []byte) bool {
	f, err := parser.ParseFile(token.NewFileSet(), tasksFlipFile, src, parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != tasksFlipPredicate || fn.Body == nil || len(fn.Body.List) != 1 {
			continue
		}
		ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return false
		}
		call, ok := ret.Results[0].(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Load" {
			return false
		}
		recv, ok := sel.X.(*ast.Ident)
		return ok && recv.Name == tasksFlipBackingVar
	}
	return false
}

// chapterMergeOrderProblems is the promise's rule over one snapshot: the
// predicate source, the op_result sites found in the tree, and the allowlist.
func chapterMergeOrderProblems(flipSrc []byte, found []opResultFinding, allowed map[string]opResultSite) []string {
	if tasksFlipPredicateIsDark(flipSrc) {
		return nil
	}
	var out []string
	if _, listed := allowed[chapterMergeWriter]; listed {
		out = append(out, fmt.Sprintf("%s is still listed in the op_result guard while %s is not the dark `return %s.Load()`: "+
			"the tasks flip can be on, and every merged group would report \"audit record not written\" (promise #28)",
			chapterMergeWriter, tasksFlipPredicate, tasksFlipBackingVar))
	}
	for _, f := range found {
		if f.file == chapterMergeFile {
			out = append(out, fmt.Sprintf("%s:%d: %s in %s while the tasks flip can be on: merge-chapter-groups must stop writing op_result: rows before the flip (promise #28)",
				f.file, f.line, f.what, f.fn))
		}
	}
	return out
}

// TestChapterMergeStopsWritingOpResultBeforeTheFlip pins promise #28 over the
// real tree.
func TestChapterMergeStopsWritingOpResultBeforeTheFlip(t *testing.T) {
	files := productionGoFiles(t)
	flip, ok := files[tasksFlipFile]
	if !ok {
		t.Fatalf("%s is missing: the predicate moved, so this promise guards nothing", tasksFlipFile)
	}
	found, _ := scanOpResultSites(t, repoRoot(t))
	if probs := chapterMergeOrderProblems(flip, found, opResultAllowed); len(probs) > 0 {
		t.Fatalf("promise #28 broken:\n%s", strings.Join(probs, "\n"))
	}
}

// TestChapterMergeOrderCellFailsWhereItShould: the promise's cell can fail.
func TestChapterMergeOrderCellFailsWhereItShould(t *testing.T) {
	dark := []byte("package books\nimport \"sync/atomic\"\nvar tasksFlip atomic.Bool\nfunc tasksFlipOn() bool { return tasksFlip.Load() }\n")
	constOn := []byte("package books\nimport \"sync/atomic\"\nvar tasksFlip atomic.Bool\nfunc tasksFlipOn() bool { return true }\n")
	orLoad := []byte("package books\nimport \"sync/atomic\"\nvar tasksFlip atomic.Bool\nfunc tasksFlipOn() bool { return tasksFlip.Load() || true }\n")
	gone := []byte("package books\n")
	listed := map[string]opResultSite{chapterMergeWriter: {1, "x"}}
	site := []opResultFinding{{chapterMergeFile, 601, "mergeChapterGroupsJob.applyOne", "CreateOperationResult"}}
	cases := []struct {
		name    string
		flip    []byte
		found   []opResultFinding
		allowed map[string]opResultSite
		want    int // messages
	}{
		{"dark flip, writer still listed: passes today's order", dark, site, listed, 0},
		{"flip on, writer still listed and present", constOn, site, listed, 2},
		{"flip on by a second condition, writer listed", orLoad, nil, listed, 1},
		{"flip on, entry removed but the call is still there", constOn, site, nil, 1},
		{"flip on, writer gone and unlisted: row 7 landed first", constOn, nil, nil, 0},
		{"predicate gone counts as can-be-on", gone, site, listed, 2},
		{"another file's site does not count", constOn, []opResultFinding{{"internal/x/y.go", 3, "f", "CreateOperationResult"}}, nil, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := chapterMergeOrderProblems(c.flip, c.found, c.allowed); len(got) != c.want {
				t.Fatalf("got %d problems %q, want %d", len(got), got, c.want)
			}
		})
	}
}
