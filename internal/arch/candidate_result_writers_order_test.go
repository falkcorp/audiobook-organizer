// file: internal/arch/candidate_result_writers_order_test.go
// version: 0.1.0
// guid: 5e3b9d12-7a40-4c68-b1f7-2d94e08a6c35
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

// Ordering promise #31 (F5-18): M4's candidate-result carry runs before the
// service starts and before anything can write the metadata_candidate_result:
// family on a store that predates it. The carry is an unconditional Set of each
// op_result row's bytes under the family key (internal/books/cutover/m4/step.go:434,
// in carryCandidates, called from stepRun at :368). If a writer of the family
// ran first, M4's Set would overwrite a newer result with the older v1 bytes of
// the same run and book.
//
// Why no writer can run first today, and what this file pins so it stays so:
//
//  1. M4 is a Data cutover step (internal/books/cutover/steps.go: m4Steps[0] goes
//     to Flip.Data), and Data steps run in P4b: core/kernel/boot.go phases P4b
//     (migrateStorage, which calls db.Migrate at core/kernel/storage.go:295)
//     before P4c (stores built over the migrated keyspaces) and P5 (services).
//     Jobs and routes register and run only from P5 on.
//     TestCandidateResultCarryRunsBeforeServices reads those three facts out of
//     the syntax and fails when any of them changes.
//  2. Writers of the family are listed. TestCandidateResultWritersAreServiceSide
//     fails for a production site that writes the family (a PutCandidateResult
//     selection, or the key literal or CandidateResultPrefix) outside the store
//     implementation and M4 unless it is in candidateWriterAllowed, and fails
//     for an entry in a place that runs before services (the cutover tree, books'
//     boot files, core/), whether or not it is listed. A new writer therefore
//     has to name the job or route that is its only caller; it cannot be a boot
//     step or a store-open hook.
//
// Writers at this base: none outside the store and M4 (the gated writers of
// groups A and B are the entries that will appear here).

const (
	candidateFamilyLiteral = "metadata_candidate_result:"
	candidateStoreDir      = "internal/books/store"
	candidateM4Dir         = "internal/books/cutover/m4"

	kernelBootFile    = "core/kernel/boot.go"
	kernelStorageFile = "core/kernel/storage.go"
	cutoverStepsFile  = "internal/books/cutover/steps.go"
)

// candidateWriterMethods are the store methods that write the family.
var candidateWriterMethods = map[string]bool{"PutCandidateResult": true}

// candidateWriterIdents spell the family's key prefix without the literal.
var candidateWriterIdents = map[string]bool{"CandidateResultPrefix": true}

// candidateServiceSidePrefixes are where a writer may live: code a job, route or
// plugin registers, which runs from P5 on.
var candidateServiceSidePrefixes = []string{
	"internal/server/",
	"internal/maintenance/",
	"internal/plugins/",
	"internal/metabatch/",
}

// candidateBootSide are places that run at or before P4b, where a writer would
// run before M4 finishes. A writer here fails even when it is listed.
var candidateBootSide = []string{
	"internal/books/cutover/",
	"internal/books/boot",
	"internal/books/cutover.go",
	"internal/books/options.go",
	"core/",
}

// candidateWriterAllowed is the list of writer functions, keyed "<file>:<func>"
// with the entry's reason: which job or route is its only caller. Empty at this
// base. An entry without a reason fails.
var candidateWriterAllowed = map[string]string{}

// candidateWriterSite is one scanned writer.
type candidateWriterSite struct {
	file, fn, what string
	line           int
}

func (s candidateWriterSite) key() string { return s.file + ":" + s.fn }

// scanCandidateWriters returns every writer under root outside the store
// implementation, M4 and generated mocks, and the number of Go files read.
func scanCandidateWriters(t *testing.T, root string) (found []candidateWriterSite, files int) {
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
			if rel == candidateStoreDir || rel == candidateM4Dir {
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
		add := func(pos token.Pos, what string) {
			found = append(found, candidateWriterSite{rel, enclosingFuncName(f, pos), what, fset.Position(pos).Line})
		}
		ast.Inspect(f, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.SelectorExpr:
				if candidateWriterMethods[n.Sel.Name] || candidateWriterIdents[n.Sel.Name] {
					add(n.Sel.Pos(), n.Sel.Name)
				}
			case *ast.BasicLit:
				if n.Kind != token.STRING {
					return true
				}
				v, uerr := strconv.Unquote(n.Value)
				if uerr != nil {
					v = n.Value
				}
				if strings.Contains(v, candidateFamilyLiteral) {
					add(n.Pos(), strconv.Quote(candidateFamilyLiteral))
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

// candidateWriterProblems checks the scan against the list: one message per
// violation, sorted.
func candidateWriterProblems(found []candidateWriterSite, allowed map[string]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range found {
		seen[s.key()] = true
		if boot := bootSidePrefix(s.file); boot != "" {
			out = append(out, fmt.Sprintf("%s:%d: %s in %s writes the metadata_candidate_result family from %s, which runs before M4 finishes (P4b): "+
				"a writer there is overwritten by M4's carry of the same run and book; move it into the job or route that writes the result",
				s.file, s.line, s.what, s.fn, boot))
			continue
		}
		if !hasAnyPrefix(s.file, candidateServiceSidePrefixes) {
			out = append(out, fmt.Sprintf("%s:%d: %s in %s is not in a service-side tree (%s): a writer of the metadata_candidate_result family must be a job or route",
				s.file, s.line, s.what, s.fn, strings.Join(candidateServiceSidePrefixes, ", ")))
			continue
		}
		if reason, ok := allowed[s.key()]; !ok {
			out = append(out, fmt.Sprintf("%s:%d: new %s site in %s: add %q to candidateWriterAllowed with the job or route that is its only caller "+
				"(it runs after P5, so after M4's carry)", s.file, s.line, s.what, s.fn, s.key()))
		} else if strings.TrimSpace(reason) == "" {
			out = append(out, fmt.Sprintf("allowlist entry %s has no reason: name the job or route that is its only caller", s.key()))
		}
	}
	for key := range allowed {
		if !seen[key] {
			out = append(out, fmt.Sprintf("stale allowlist entry %s: no writer is left: delete the entry", key))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func bootSidePrefix(file string) string {
	for _, p := range candidateBootSide {
		if strings.HasPrefix(file, p) {
			return p
		}
	}
	return ""
}

func hasAnyPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// TestCandidateResultWritersAreServiceSide: nothing writes the family before
// services start, and every writer is listed with its caller.
func TestCandidateResultWritersAreServiceSide(t *testing.T) {
	root := repoRoot(t)
	found, files := scanCandidateWriters(t, root)
	if files < 500 {
		t.Fatalf("the scan is broken, not the code: it read %d Go files", files)
	}
	for _, msg := range candidateWriterProblems(found, candidateWriterAllowed) {
		t.Error(msg)
	}
}

// phaseOrder returns, for the function fn of src, the source order of the
// k.phase(<ident>, ...) calls it makes, as the ident names.
func phaseOrder(src []byte, fn string) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "boot.go", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var order []string
	found := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || fd.Name.Name != fn || fd.Body == nil {
			continue
		}
		found = true
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "phase" {
				return true
			}
			if id, ok := call.Args[0].(*ast.Ident); ok {
				order = append(order, id.Name)
			}
			return true
		})
	}
	if !found {
		return nil, fmt.Errorf("function %s not found", fn)
	}
	return order, nil
}

// callsIn reports whether function fn (a plain function or a method, by bare
// name) in src has a call to a selector or function named callee.
func callsIn(src []byte, fn, callee string) bool {
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fn || fd.Body == nil {
			continue
		}
		hit := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				switch c := call.Fun.(type) {
				case *ast.SelectorExpr:
					hit = hit || c.Sel.Name == callee
				case *ast.Ident:
					hit = hit || c.Name == callee
				}
			}
			return true
		})
		return hit
	}
	return false
}

// m4RunsAsDataStep reports whether steps.go appends M4's runs step (m4Steps[0])
// to Flip.Data and its other step to InPlace, the split that makes the carry a
// P4b data step and not a later in-place rewrite.
func m4RunsAsDataStep(src []byte) bool {
	f, err := parser.ParseFile(token.NewFileSet(), "steps.go", src, parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	ok := false
	ast.Inspect(f, func(n ast.Node) bool {
		as, isAssign := n.(*ast.AssignStmt)
		if !isAssign || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		lhs, isSel := as.Lhs[0].(*ast.SelectorExpr)
		call, isCall := as.Rhs[0].(*ast.CallExpr)
		if !isSel || !isCall || lhs.Sel.Name != "Data" {
			return true
		}
		if id, isID := call.Fun.(*ast.Ident); !isID || id.Name != "append" {
			return true
		}
		for _, a := range call.Args[1:] {
			if ix, isIx := a.(*ast.IndexExpr); isIx {
				if id, isID := ix.X.(*ast.Ident); isID && id.Name == "m4Steps" {
					if lit, isLit := ix.Index.(*ast.BasicLit); isLit && lit.Value == "0" {
						ok = true
					}
				}
			}
		}
		return true
	})
	return ok
}

// carryProblems checks the three facts that put M4's carry ahead of the
// services, over the three source files.
func carryProblems(boot, storage, steps, m4Step []byte) []string {
	var out []string
	order, err := phaseOrder(boot, "boot")
	if err != nil {
		return []string{kernelBootFile + ": " + err.Error()}
	}
	idx := func(name string) int { return slices.Index(order, name) }
	p4b, p4c, p5 := idx("phaseP4b"), idx("phaseP4c"), idx("phaseP5")
	if p4b < 0 || p4c < 0 || p5 < 0 {
		out = append(out, fmt.Sprintf("%s: boot() no longer calls k.phase for each of phaseP4b, phaseP4c, phaseP5 (saw %v): "+
			"M4's carry must run in P4b, before the services of P5", kernelBootFile, order))
	} else if !(p4b < p4c && p4c < p5) {
		out = append(out, fmt.Sprintf("%s: boot() runs the phases in the order %v: P4b (data migrations, M4's carry) must come before P4c and P5 (services)",
			kernelBootFile, order))
	}
	if !callsIn(storage, "migrateStorage", "Migrate") {
		out = append(out, kernelStorageFile+": migrateStorage no longer calls Migrate: the Data steps (M4's carry) would not run in P4b")
	}
	if !m4RunsAsDataStep(steps) {
		out = append(out, cutoverStepsFile+": m4Steps[0] is no longer appended to Flip.Data: the candidate-result carry would not run as a P4b data step")
	}
	if !callsIn(m4Step, "stepRun", "carryCandidates") {
		out = append(out, "internal/books/cutover/m4/step.go: stepRun no longer calls carryCandidates: the family is not carried in the run's chunk")
	}
	return out
}

// TestCandidateResultCarryRunsBeforeServices pins the boot ordering the promise
// rests on: the data migrations (M4's carry) run in P4b, before P4c and P5.
func TestCandidateResultCarryRunsBeforeServices(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) []byte {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return b
	}
	for _, msg := range carryProblems(read(kernelBootFile), read(kernelStorageFile), read(cutoverStepsFile), read("internal/books/cutover/m4/step.go")) {
		t.Error(msg)
	}
}

// TestCandidateResultOrderCellFailsWhereItShould is the bypass table: each case
// is a tiny tree or source and must FAIL the way named, or pass for a control.
func TestCandidateResultOrderCellFailsWhereItShould(t *testing.T) {
	tree := func(t *testing.T, files map[string]string) string {
		root := t.TempDir()
		for rel, src := range files {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	writer := "package w\n\nfunc W(s interface{ PutCandidateResult(int) error }) error { return s.PutCandidateResult(1) }\n"
	type wcase struct {
		name    string
		files   map[string]string
		allowed map[string]string
		want    []string
	}
	wcases := []wcase{
		{name: "an unlisted job writer fails", files: map[string]string{"internal/maintenance/jobs/w.go": writer}, want: []string{"internal/maintenance/jobs/w.go:3: new PutCandidateResult site in W"}},
		{name: "a listed job writer passes", files: map[string]string{"internal/maintenance/jobs/w.go": writer}, allowed: map[string]string{"internal/maintenance/jobs/w.go:W": "candidate-fetch job"}},
		{name: "a listed writer with no reason fails", files: map[string]string{"internal/maintenance/jobs/w.go": writer}, allowed: map[string]string{"internal/maintenance/jobs/w.go:W": " "}, want: []string{"has no reason"}},
		{name: "a writer in a cutover step runs before M4 even when listed", files: map[string]string{"internal/books/cutover/other/w.go": writer}, allowed: map[string]string{"internal/books/cutover/other/w.go:W": "x"}, want: []string{"runs before M4 finishes"}},
		{name: "a writer in books' boot file runs before M4", files: map[string]string{"internal/books/boot.go": writer}, want: []string{"runs before M4 finishes"}},
		{name: "a writer in core runs before M4", files: map[string]string{"core/kernel/w.go": writer}, want: []string{"runs before M4 finishes"}},
		{name: "a writer outside the service trees fails", files: map[string]string{"pkg/w/w.go": writer}, want: []string{"is not in a service-side tree"}},
		{name: "the key literal is a writer", files: map[string]string{"internal/server/k.go": "package s\n\nfunc k(r, b string) string { return \"metadata_candidate_result:\" + r + \":\" + b }\n"}, want: []string{"internal/server/k.go:3: new \"metadata_candidate_result:\" site in k"}},
		{name: "the prefix constant is a writer", files: map[string]string{"internal/server/p.go": "package s\n\nfunc p(store interface{ X() }) string { return store.CandidateResultPrefix }\n"}, want: []string{"new CandidateResultPrefix site in p"}},
		{name: "a method value alias is a writer", files: map[string]string{"internal/server/m.go": "package s\n\nfunc m(s interface{ PutCandidateResult(int) error }) { fn := s.PutCandidateResult; _ = fn(1) }\n"}, want: []string{"new PutCandidateResult site in m"}},
		{name: "a stale entry fails", files: map[string]string{"internal/server/o.go": "package s\n\nfunc o() {}\n"}, allowed: map[string]string{"internal/server/o.go:gone": "x"}, want: []string{"stale allowlist entry internal/server/o.go:gone"}},
		{name: "M4, the store implementation and mocks are not scanned", files: map[string]string{
			"internal/books/cutover/m4/c.go": writer,
			"internal/books/store/s.go":      writer,
			"internal/server/mocks/m.go":     writer,
			"internal/server/t_test.go":      writer,
		}},
	}
	for _, tc := range wcases {
		t.Run(tc.name, func(t *testing.T) {
			found, _ := scanCandidateWriters(t, tree(t, tc.files))
			got := candidateWriterProblems(found, tc.allowed)
			if len(tc.want) == 0 {
				if len(got) != 0 {
					t.Fatalf("expected a clean pass, got %v", got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("expected %d messages %v, got %d: %v", len(tc.want), tc.want, len(got), got)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("message %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}

	const bootOK = "package k\n\nfunc boot() {\n\tk.phase(phaseP4b, f)\n\tk.phase(phaseP4c, f)\n\tk.phase(phaseP5, f)\n}\n"
	const storageOK = "package k\n\nfunc (k *Kernel) migrateStorage() error {\n\treturn db.Migrate(ctx)\n}\n"
	const stepsOK = "package c\n\nfunc NewFlip() {\n\tf.Data = append(f.Data, m4Steps[0], m5Step)\n\tf.InPlace = append(f.InPlace, m4Steps[1])\n}\n"
	const m4OK = "package m4\n\nfunc (m *M) stepRun() error {\n\tbad, err := carryCandidates(w, c)\n\t_ = bad\n\treturn err\n}\n"
	type ccase struct {
		name                      string
		boot, storage, steps, m4s string
		want                      string // substring of the one message; "" is a clean pass
	}
	ccases := []ccase{
		{name: "the shipped shape passes", boot: bootOK, storage: storageOK, steps: stepsOK, m4s: m4OK},
		{name: "services before the migrations fail", boot: "package k\n\nfunc boot() {\n\tk.phase(phaseP5, f)\n\tk.phase(phaseP4b, f)\n\tk.phase(phaseP4c, f)\n}\n", storage: storageOK, steps: stepsOK, m4s: m4OK, want: "must come before P4c and P5"},
		{name: "stores built before the migrations fail", boot: "package k\n\nfunc boot() {\n\tk.phase(phaseP4c, f)\n\tk.phase(phaseP4b, f)\n\tk.phase(phaseP5, f)\n}\n", storage: storageOK, steps: stepsOK, m4s: m4OK, want: "must come before P4c and P5"},
		{name: "a missing phase fails", boot: "package k\n\nfunc boot() {\n\tk.phase(phaseP4b, f)\n\tk.phase(phaseP5, f)\n}\n", storage: storageOK, steps: stepsOK, m4s: m4OK, want: "no longer calls k.phase for each of"},
		{name: "migrateStorage without Migrate fails", boot: bootOK, storage: "package k\n\nfunc (k *Kernel) migrateStorage() error { return nil }\n", steps: stepsOK, m4s: m4OK, want: "migrateStorage no longer calls Migrate"},
		{name: "the runs step moved to InPlace fails", boot: bootOK, storage: storageOK, steps: "package c\n\nfunc NewFlip() {\n\tf.Data = append(f.Data, m5Step)\n\tf.InPlace = append(f.InPlace, m4Steps[0], m4Steps[1])\n}\n", m4s: m4OK, want: "no longer appended to Flip.Data"},
		{name: "a carry that is not called fails", boot: bootOK, storage: storageOK, steps: stepsOK, m4s: "package m4\n\nfunc (m *M) stepRun() error { return nil }\n", want: "stepRun no longer calls carryCandidates"},
	}
	for _, tc := range ccases {
		t.Run(tc.name, func(t *testing.T) {
			got := carryProblems([]byte(tc.boot), []byte(tc.storage), []byte(tc.steps), []byte(tc.m4s))
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("expected a clean pass, got %v", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("expected one message containing %q, got %v", tc.want, got)
			}
		})
	}
}
