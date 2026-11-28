// file: internal/arch/op_result_calls_test.go
// version: 0.1.0
// guid: 6c0e4b9a-2d57-4f81-9a3c-b17e5d8f0a64
// last-edited: 2026-11-28

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// F5-18 moves every per-run result row off the op_result:<run>:<book> key
// family. Under the tasks flip a store opened with tasks=true refuses
// CreateOperationResult, so each production site that still writes or reads
// that family either breaks at flip-on or keeps serving rows core no longer
// owns. This guard keeps the set of those sites from growing and forces it to
// shrink: a site that is not listed fails the test, and a listed site that no
// longer exists fails the test too, so deleting the last call is also the
// moment its allowlist entry has to go. The end state is an empty list, after
// which CreateOperationResult and GetOperationResults leave the store
// interface (iface_ops.go).
//
// What counts as a site, read from the syntax of every non-test Go file:
//   - a selection of CreateOperationResult, GetOperationResults or
//     GetOperationResultsPage, whether a call or a method value (so `f := s.CreateOperationResult` is a site);
//   - a string literal that contains "op_result:".
//
// An interface method spec, a method declaration and a comment are not sites.
// internal/books/store (the implementation and its decorators) and generated
// mocks are not scanned: they define the methods and the family.

// opResultMethods are the store methods that write or read the family.
var opResultMethods = map[string]bool{
	"CreateOperationResult":   true,
	"GetOperationResults":     true,
	"GetOperationResultsPage": true,
}

// opResultKeyLiteral is the family prefix a string literal must not spell
// outside the store implementation.
const opResultKeyLiteral = "op_result:"

// opResultStoreDir is the store implementation: it is where the methods and the
// key family live, not a user of them.
const opResultStoreDir = "internal/books/store"

// opResultSite is one allowlist entry: how many sites the function holds and who
// is moving them. The count makes a second call added to an already-listed
// function a failure, not a silent pass.
type opResultSite struct {
	n     int
	owner string
}

// opResultAllowed is the shrinking allowlist, keyed "<file>:<function>" (a
// method is "<Type>.<Method>"; a package-level initializer is "<init>"), seeded
// with every site at the F1 base. Lower a count, or delete the entry, in the
// commit that removes the call; never raise one.
var opResultAllowed = map[string]opResultSite{
	"internal/books/cutover/m4/head.go:<init>":                                                            {1, "M4 migration reader of the v1 key; retires with the v1 family (F1 step 4 carries candidate rows, the rest stay quarantined or dropped)"},
	"internal/maintenance/jobs/backfill_merge_undo_pointers.go:backfillMergeUndoPointersJob.recordResult": {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/maintenance/jobs/bulk_deluge_import.go:bulkDelugeImportJob.Run":                             {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/maintenance/jobs/merge_chapter_groups.go:mergeChapterGroupsJob.applyOne":                    {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/maintenance/jobs/revert_metadata_fetch.go:revertMetadataFetchJob.Run":                       {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/maintenance/jobs/scan_composer_tags.go:scanComposerTagsJob.Run":                             {3, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/metabatch/candidates.go:LatestMatchedBookIDs":                                               {1, "F2: metabatch run lookups re-pointed to tasks.Client and the new family"},
	"internal/plugins/maintenance/deps_jobs.go:booksJobsStore.CreateOperationResult":                      {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/server/apply_when_scanned_op.go:Server.applyOpResultCandidateLocked":                        {1, "group A: apply-when-scanned (writer takes a gated writer; reader moves to the shared loader in F2)"},
	"internal/server/apply_when_scanned_op.go:Server.loadOpResultApplyInputs":                             {1, "group A: apply-when-scanned (writer takes a gated writer; reader moves to the shared loader in F2)"},
	"internal/server/bulk_apply_preview.go:bulkApplyPreviewCore":                                          {2, "group B: preview (4c drops the report rows; the reader adopts the shared loader)"},
	"internal/server/bulk_apply_preview.go:writePreviewIndexRow":                                          {1, "group B: preview (4c drops the report rows; the reader adopts the shared loader)"},
	"internal/server/maintenance_fixups.go:Server.handleGetComposerScanResults":                           {1, "F1 non-candidate writer/reader, see f518-op-result-writers-table.md; home decided in the table"},
	"internal/server/metadata_batch_candidates.go:Server.handleGetLatestMetadataFetch":                    {1, "F2: route re-point to the new family (H1 for reject/unreject; readers to GetCandidateResults)"},
	"internal/server/metadata_batch_candidates.go:Server.handleGetOperationResults":                       {1, "F2: route re-point to the new family (H1 for reject/unreject; readers to GetCandidateResults)"},
	"internal/server/metadata_batch_candidates.go:Server.handleRejectCandidates":                          {2, "F2: route re-point to the new family (H1 for reject/unreject; readers to GetCandidateResults)"},
	"internal/server/metadata_batch_candidates.go:Server.handleUnrejectCandidates":                        {2, "F2: route re-point to the new family (H1 for reject/unreject; readers to GetCandidateResults)"},
	"internal/server/metadata_batch_candidates.go:latestMetadataResultsByBook":                            {1, "F2: route re-point to the new family (H1 for reject/unreject; readers to GetCandidateResults)"},
	"internal/server/metadata_candidate_op.go:candidateFetchCore":                                         {2, "group B: candidate-fetch gated writer (headCandidateFetch forwards the store methods until then)"},
	"internal/server/metadata_candidate_op.go:headCandidateFetch.CreateOperationResult":                   {1, "group B: candidate-fetch gated writer (headCandidateFetch forwards the store methods until then)"},
	"internal/server/metadata_candidate_op.go:headCandidateFetch.GetOperationResults":                     {1, "group B: candidate-fetch gated writer (headCandidateFetch forwards the store methods until then)"},
	"internal/server/metadata_ops.go:Server.runBulkMetadataFetchAll":                                      {3, "F1 non-candidate writer/reader (bulk-metadata-fetch), see f518-op-result-writers-table.md"},
	"internal/server/metadata_ops.go:Server.runBulkMetadataFetchForBookIDs":                               {3, "F1 non-candidate writer/reader (bulk-metadata-fetch), see f518-op-result-writers-table.md"},
}

// opResultFinding is one scanned site.
type opResultFinding struct {
	file string // slash path relative to the scan root
	line int
	fn   string
	what string // the selector name, or the literal
}

func (f opResultFinding) key() string { return f.file + ":" + f.fn }

// enclosingFuncName names the declaration that holds pos: "Func", "Type.Method",
// or "<init>" outside any function.
func enclosingFuncName(f *ast.File, pos token.Pos) string {
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || pos < fd.Pos() || pos > fd.End() {
			continue
		}
		if fd.Recv == nil || len(fd.Recv.List) == 0 {
			return fd.Name.Name
		}
		t := fd.Recv.List[0].Type
		for {
			switch x := t.(type) {
			case *ast.StarExpr:
				t = x.X
				continue
			case *ast.IndexExpr:
				t = x.X
				continue
			case *ast.IndexListExpr:
				t = x.X
				continue
			case *ast.Ident:
				return x.Name + "." + fd.Name.Name
			}
			return fd.Name.Name
		}
	}
	return "<init>"
}

// scanOpResultSites returns every site under root and the number of Go files
// read. It reads the directory tree, not go list's file set, so a file behind a
// build tag or another GOOS, a cgo file, a nested module and the root main
// package are all scanned.
func scanOpResultSites(t *testing.T, root string) (found []opResultFinding, files int) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".worktrees", "node_modules", "vendor", "web", ".standards", "mocks":
				return filepath.SkipDir
			}
			if rel == opResultStoreDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			t.Errorf("parse %s: %v", path, perr)
			return nil
		}
		files++
		ast.Inspect(f, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.SelectorExpr:
				if opResultMethods[n.Sel.Name] {
					found = append(found, opResultFinding{rel, fset.Position(n.Sel.Pos()).Line, enclosingFuncName(f, n.Pos()), n.Sel.Name})
				}
			case *ast.BasicLit:
				if n.Kind != token.STRING {
					return true
				}
				v, uerr := strconv.Unquote(n.Value)
				if uerr != nil {
					v = n.Value
				}
				if strings.Contains(v, opResultKeyLiteral) {
					found = append(found, opResultFinding{rel, fset.Position(n.Pos()).Line, enclosingFuncName(f, n.Pos()), strconv.Quote(opResultKeyLiteral)})
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found, files
}

// checkOpResultSites compares the scan with the allowlist and returns one
// message per violation, sorted. A site in a function that is not listed names
// its file:line; a listed function with fewer sites than its count (or none)
// is stale.
func checkOpResultSites(found []opResultFinding, allowed map[string]opResultSite) []string {
	byKey := map[string][]opResultFinding{}
	for _, f := range found {
		byKey[f.key()] = append(byKey[f.key()], f)
	}
	var out []string
	for key, sites := range byKey {
		ent, ok := allowed[key]
		switch {
		case !ok:
			for _, f := range sites {
				out = append(out, fmt.Sprintf("%s:%d: new %s site in %s: results move to the metadata_candidate_result family "+
					"(or the run's Result); do not add a user of the op_result: family", f.file, f.line, f.what, f.fn))
			}
		case len(sites) > ent.n:
			for i := ent.n; i < len(sites); i++ {
				f := sites[i]
				out = append(out, fmt.Sprintf("%s:%d: %s in %s is site %d but the allowlist holds %d: the list only shrinks",
					f.file, f.line, f.what, f.fn, i+1, ent.n))
			}
		case len(sites) < ent.n:
			out = append(out, fmt.Sprintf("stale allowlist entry %s: it lists %d sites and %d remain: lower the count (delete the entry at 0)",
				key, ent.n, len(sites)))
		}
	}
	for key, ent := range allowed {
		if _, ok := byKey[key]; !ok {
			out = append(out, fmt.Sprintf("stale allowlist entry %s (%s): no site is left: delete the entry", key, ent.owner))
		}
	}
	slices.Sort(out)
	return out
}

// TestNoOpResultCalls: no production file outside internal/books/store grows a
// new user of the op_result: family, and the allowlist holds exactly the sites
// that exist.
func TestNoOpResultCalls(t *testing.T) {
	root := repoRoot(t)
	found, files := scanOpResultSites(t, root)
	if files < 500 {
		t.Fatalf("the scan is broken, not the code: it read %d Go files", files)
	}
	if len(found) == 0 {
		t.Fatalf("the scan is broken, not the code: it saw no op_result site at all")
	}
	for _, msg := range checkOpResultSites(found, opResultAllowed) {
		t.Error(msg)
	}
}

// TestOpResultScanFailsWhereItShould is the bypass table: each case builds a
// tiny tree and expects the guard to FAIL with the named message, or, for the
// controls, to pass. It proves TestNoOpResultCalls can fail.
func TestOpResultScanFailsWhereItShould(t *testing.T) {
	type tcase struct {
		name    string
		files   map[string]string
		allowed map[string]opResultSite
		want    []string // substrings, one per expected message; nil means a clean pass
	}
	listed := map[string]opResultSite{"w/a.go:f": {1, "owner"}}
	cases := []tcase{
		{
			name:    "a listed call passes",
			files:   map[string]string{"w/a.go": "package w\n\nfunc f(s interface{ CreateOperationResult(int) error }) error { return s.CreateOperationResult(1) }\n"},
			allowed: listed,
		},
		{
			name:  "a new call fails by file:line",
			files: map[string]string{"w/b.go": "package w\n\nfunc g(s interface{ GetOperationResults(string) ([]int, error) }) {\n\t_, _ = s.GetOperationResults(\"x\")\n}\n"},
			want:  []string{"w/b.go:4: new GetOperationResults site in g"},
		},
		{
			name: "an alias through a method value fails",
			files: map[string]string{"w/c.go": "package w\n\ntype T struct{}\n\nfunc (T) CreateOperationResult(int) error { return nil }\n\n" +
				"func h(t T) error {\n\tfn := t.CreateOperationResult\n\treturn fn(1)\n}\n"},
			want: []string{"w/c.go:8: new CreateOperationResult site in h"},
		},
		{
			name:  "a method expression at package level fails",
			files: map[string]string{"w/d.go": "package w\n\ntype T struct{}\n\nfunc (T) GetOperationResults(string) error { return nil }\n\nvar fn = T.GetOperationResults\n"},
			want:  []string{"w/d.go:7: new GetOperationResults site in <init>"},
		},
		{
			name:  "a paged read fails by file:line",
			files: map[string]string{"w/i.go": "package w\n\nfunc pg(s interface {\n\tGetOperationResultsPage(string, int, int) ([]int, int, error)\n}) {\n\t_, _, _ = s.GetOperationResultsPage(\"x\", 10, 0)\n}\n"},
			want:  []string{"w/i.go:6: new GetOperationResultsPage site in pg"},
		},
		{
			name:  "a key literal fails",
			files: map[string]string{"w/e.go": "package w\n\nfunc k(run, book string) string { return \"op_result:\" + run + \":\" + book }\n"},
			want:  []string{"w/e.go:3: new \"op_result:\" site in k"},
		},
		{
			name:    "a stale entry fails",
			files:   map[string]string{"w/other.go": "package w\n\nfunc unrelated() {}\n"},
			allowed: listed,
			want:    []string{"stale allowlist entry w/a.go:f"},
		},
		{
			name: "a second call in a listed function fails",
			files: map[string]string{"w/a.go": "package w\n\nfunc f(s interface{ CreateOperationResult(int) error }) error {\n" +
				"\t_ = s.CreateOperationResult(1)\n\treturn s.CreateOperationResult(2)\n}\n"},
			allowed: listed,
			want:    []string{"w/a.go:5: CreateOperationResult in f is site 2 but the allowlist holds 1"},
		},
		{
			name:    "a count above the sites left fails",
			files:   map[string]string{"w/a.go": "package w\n\nfunc f(s interface{ CreateOperationResult(int) error }) error { return s.CreateOperationResult(1) }\n"},
			allowed: map[string]opResultSite{"w/a.go:f": {2, "owner"}},
			want:    []string{"stale allowlist entry w/a.go:f: it lists 2 sites and 1 remain"},
		},
		{
			name: "a method declaration, an interface spec, a comment and a test file are not sites",
			files: map[string]string{
				"w/f.go":      "package w\n\n// CreateOperationResult and \"op_result:\" are only named here.\ntype I interface{ CreateOperationResult(int) error }\n\ntype T struct{}\n\nfunc (T) CreateOperationResult(int) error { return nil }\n",
				"w/g_test.go": "package w\n\nfunc tt(s I) { _ = s.CreateOperationResult(1) }\n",
			},
		},
		{
			name:  "a file behind a build tag is read",
			files: map[string]string{"w/h.go": "//go:build never\n\npackage w\n\nfunc tag(s interface{ CreateOperationResult(int) error }) { _ = s.CreateOperationResult(1) }\n"},
			want:  []string{"w/h.go:5: new CreateOperationResult site in tag"},
		},
		{
			name: "the store implementation and mocks are not scanned",
			files: map[string]string{
				"internal/books/store/s.go": "package store\n\nfunc a(s interface{ CreateOperationResult(int) error }) { _ = s.CreateOperationResult(1) }\n",
				"w/mocks/m.go":              "package mocks\n\nfunc b(s interface{ CreateOperationResult(int) error }) { _ = s.CreateOperationResult(1) }\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tc.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			found, _ := scanOpResultSites(t, dir)
			got := checkOpResultSites(found, tc.allowed)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d messages %q, want %d containing %q", len(got), got, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("message %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}
