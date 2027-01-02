// file: internal/books/startup_guard_test.go
// guid: 5fd8675d-ea13-48d7-901f-dc0125087744

package books

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/coremodule"
	"github.com/falkcorp/mediacore/health"

	systemhandlers "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
)

// The startup-table guard (05-health §5H.6, I4), moved here from
// internal/startup when its table became the App's health.Startup at the F8
// flip (F8-04a): every Run call names a row of the table, and every row is
// run. The table is core's rows (health.CoreStartupSteps) plus books'
// (startupSteps). core's archtest.StartupSteps loads only the core module,
// and most core rows are run by books and its server, so the guard over the
// whole process scans ABO's cmd/ and internal/ with core/kernel here.

// --- AST scan: every Run call names a row, every row is run ---

const healthImportPath = "github.com/falkcorp/mediacore/health"

// processStartupTable is every row of the App's startup table.
func processStartupTable() []health.StartupStep {
	return append(health.CoreStartupSteps(), startupSteps()...)
}

type runSite struct {
	pos  string
	name string // empty when the argument is not a string literal
}

// scanPackage finds the (*health.Startup).Run calls in one package's files.
// There is no type information (go/types needs an importer this module does
// not carry), so a receiver counts as a *health.Startup when its final name
// was declared in this package with type *health.Startup, or assigned from
// health.NewStartup (its first result) or from a function of this package
// whose first result is *health.Startup.
// The filter is per PACKAGE, not per file: a Steps field or function can be
// declared in one file and its Run called in another.
//
// foreign holds the EXPORTED field and function names that other scanned
// packages declare with type *startup.Steps (see exportedStepsNames), so a
// value reached across a package boundary -- cmd calling
// s.life.cfg.StartupSteps.Run, where StartupSteps is declared in package
// server -- is recognised too, even in a package that never imports health. Matching
// is by final name only, so an unrelated field that happens to share such a
// name over-reports (a spurious failure, never a missed site).
//
// Remaining blind spot: method values (r := steps.Run; r("x", f)) and Steps
// passed through an interface. A site missed that way still fails closed at
// runtime, because Run rejects a name that is not a Table row.
func scanPackage(fset *token.FileSet, files []*ast.File, foreign map[string]bool) []runSite {
	aliases := importAliases(files)
	if len(aliases) == 0 && len(foreign) == 0 {
		return nil
	}
	isStepsType := func(e ast.Expr) bool { return isStepsTypeExpr(e, aliases) }
	// health.NewStartup(...).
	var isNewCall func(e ast.Expr) bool
	isNewCall = func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "NewStartup" {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && aliases[id.Name]
	}
	lastName := func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			return x.Sel.Name
		}
		return ""
	}
	// Functions and methods of this package whose first result is a
	// *health.Startup (e.g. the server's startupStepsFor): a variable
	// assigned from one of them is a Startup value too.
	returnsSteps := map[string]bool{}
	for n := range foreign {
		returnsSteps[n] = true
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Type.Results == nil || len(fd.Type.Results.List) == 0 {
				continue
			}
			if isStepsType(fd.Type.Results.List[0].Type) {
				returnsSteps[fd.Name.Name] = true
			}
		}
	}
	isNewCall = func(prev func(ast.Expr) bool) func(ast.Expr) bool {
		return func(e ast.Expr) bool {
			if prev(e) {
				return true
			}
			call, ok := e.(*ast.CallExpr)
			return ok && returnsSteps[lastName(call.Fun)]
		}
	}(isNewCall)

	names := map[string]bool{}
	for n := range foreign {
		names[n] = true
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Field:
				if isStepsType(x.Type) {
					for _, id := range x.Names {
						names[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				if x.Type != nil && isStepsType(x.Type) {
					for _, id := range x.Names {
						names[id.Name] = true
					}
				}
				for i, v := range x.Values {
					if isNewCall(v) && i < len(x.Names) {
						names[x.Names[i].Name] = true
					}
				}
			case *ast.AssignStmt:
				for i, v := range x.Rhs {
					if isNewCall(v) && i < len(x.Lhs) {
						// One call with several results (st, err :=
						// health.NewStartup(...)) assigns its first to Lhs[0].
						if n := lastName(x.Lhs[i]); n != "" {
							names[n] = true
						}
					}
				}
			}
			return true
		})
	}

	var sites []runSite
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Run" || !names[lastName(sel.X)] {
				return true
			}
			s := runSite{pos: fset.Position(call.Pos()).String()}
			// Run(ctx, name, fn): the name is the second argument.
			if len(call.Args) > 1 {
				if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s.name, _ = strconv.Unquote(lit.Value)
				}
			}
			sites = append(sites, s)
			return true
		})
	}
	return sites
}

// importAliases returns the names under which files import core health.
func importAliases(files []*ast.File) map[string]bool {
	aliases := map[string]bool{}
	for _, f := range files {
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == healthImportPath {
				alias := "health"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				aliases[alias] = true
			}
		}
	}
	return aliases
}

// isStepsTypeExpr reports whether e is *<alias>.Startup for an import alias
// of core health.
func isStepsTypeExpr(e ast.Expr, aliases map[string]bool) bool {
	star, ok := e.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Startup" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && aliases[id.Name]
}

// exportedStepsNames returns the exported struct-field names declared with
// type *health.Startup and the exported functions/methods whose first result
// is *health.Startup, in one package. scanRepo unions these across packages and
// hands them to scanPackage as foreign names.
func exportedStepsNames(files []*ast.File) map[string]bool {
	aliases := importAliases(files)
	out := map[string]bool{}
	if len(aliases) == 0 {
		return out
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Field:
				if isStepsTypeExpr(x.Type, aliases) {
					for _, id := range x.Names {
						if id.IsExported() {
							out[id.Name] = true
						}
					}
				}
			case *ast.FuncDecl:
				if x.Name.IsExported() && x.Type.Results != nil && len(x.Type.Results.List) > 0 &&
					isStepsTypeExpr(x.Type.Results.List[0].Type, aliases) {
					out[x.Name.Name] = true
				}
			}
			return true
		})
	}
	return out
}

// foreignFor returns the exported Steps names of every package except own.
func foreignFor(own string, exported map[string]map[string]bool) map[string]bool {
	out := map[string]bool{}
	for dir, names := range exported {
		if dir == own {
			continue
		}
		for n := range names {
			out[n] = true
		}
	}
	return out
}

// checkSites returns one message per violation: a non-literal name, a name
// missing from table, or a table row no site runs.
func checkSites(sites []runSite, table []health.StartupStep) []string {
	var problems []string
	rows := map[string]bool{}
	for _, st := range table {
		rows[st.Name] = true
	}
	used := map[string]bool{}
	for _, s := range sites {
		if s.name == "" {
			problems = append(problems, fmt.Sprintf("%s: step names must be literals", s.pos))
			continue
		}
		if !rows[s.name] {
			problems = append(problems, fmt.Sprintf("%s: step %q is missing from the startup table", s.pos, s.name))
		}
		used[s.name] = true
	}
	for _, st := range table {
		if !used[st.Name] {
			problems = append(problems, fmt.Sprintf("startup table row %q is never run (dead row)", st.Name))
		}
	}
	sort.Strings(problems)
	return problems
}

func guardRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

func scanStartupSites(t *testing.T) []runSite {
	t.Helper()
	root := guardRepoRoot(t)
	fset := token.NewFileSet()
	byDir := map[string][]*ast.File{}
	// core's kernel runs the EnsureSecureStateDir row (P0); everything else
	// that runs a step is ABO's.
	for _, top := range []string{filepath.Join(root, "cmd"), filepath.Join(root, "internal"), coremodule.File(t, "kernel")} {
		err := filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "testdata", "vendor", "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], f)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	exported := map[string]map[string]bool{}
	for dir, files := range byDir {
		exported[dir] = exportedStepsNames(files)
	}
	var sites []runSite
	for dir, files := range byDir {
		sites = append(sites, scanPackage(fset, files, foreignFor(dir, exported))...)
	}
	return sites
}

// TestStartupTable_MatchesRunCallSites fails on a Run call whose name is not
// a literal or not a row (missing row), and on a row no Run call names (dead
// row).
func TestStartupTable_MatchesRunCallSites(t *testing.T) {
	table := processStartupTable()
	sites := scanStartupSites(t)
	// Positive control: every row is run at least once, so a working scanner
	// finds at least len(table) sites. Fewer means the scanner lost them.
	if len(sites) < len(table) {
		t.Fatalf("scanner found %d Run sites, fewer than the %d table rows: scanner broken or call sites removed", len(sites), len(table))
	}
	for _, p := range checkSites(sites, table) {
		t.Error(p)
	}
}

// TestStartupDegradedTokensMatchTheTable pins the tokens /health may carry for
// a degraded startup step (handlers/system's constants, which sit below the
// packages that declare the rows) to the table's Degraded rows: every row's
// token is one of them, and each of them is a row's.
func TestStartupDegradedTokensMatchTheTable(t *testing.T) {
	var got []string
	for _, st := range processStartupTable() {
		if st.Class == health.Degraded {
			got = append(got, st.Token)
		}
	}
	slices.Sort(got)
	want := []string{systemhandlers.DegradedSearchIndex}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the table's Degraded tokens = %v, handlers/system's startup tokens = %v", got, want)
	}
}

// TestStartupGuard_Controls proves the scanner and checker reject what they
// claim to, on in-memory sources, so a green repo scan means something.
func TestStartupGuard_Controls(t *testing.T) {
	const src = `package p

import (
	"context"

	"github.com/falkcorp/mediacore/health"
)

type srv struct{ steps *health.Startup }

type other struct{}

func (other) Run(context.Context, string, func(context.Context) error) error { return nil }

func stepsOf(s *srv) *health.Startup { return s.steps }

func f(ctx context.Context, s *srv, name string) {
	st, _ := health.NewStartup(nil, nil)
	_ = st.Run(ctx, "initializeStore", nil)
	via := stepsOf(s)
	_ = via.Run(ctx, "initializeStore", nil)
	_ = s.steps.Run(ctx, name, nil)
	_ = s.steps.Run(ctx, "not-a-row", nil)
	var o other
	_ = o.Run(ctx, "ignored: not a Startup value", nil)
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	sites := scanPackage(fset, []*ast.File{f}, nil)
	if len(sites) != 4 {
		t.Fatalf("found %d sites, want 4 (the other.Run call must not count): %+v", len(sites), sites)
	}
	table := []health.StartupStep{
		{Name: "initializeStore", Class: health.Fatal, Reason: "r"},
		{Name: "dead", Class: health.Fatal, Reason: "r"},
	}
	got := strings.Join(checkSites(sites, table), "\n")
	for _, want := range []string{"step names must be literals", `step "not-a-row" is missing`, `row "dead" is never run`} {
		if !strings.Contains(got, want) {
			t.Errorf("checker output lacks %q:\n%s", want, got)
		}
	}

	// A package that never imports health yields no sites at all.
	const noImport = `package q
func g(x interface{ Run(any, string, func() error) error }) { _ = x.Run(nil, "initializeStore", nil) }
`
	g, err := parser.ParseFile(fset, "q.go", noImport, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if got := scanPackage(fset, []*ast.File{g}, nil); len(got) != 0 {
		t.Fatalf("package without the import produced sites %+v", got)
	}
}

// TestStartupGuard_CrossPackageControl: package a exports a *health.Startup
// field and a getter; package b reaches them through a value of a's type
// WITHOUT importing health (the server -> cfg.StartupSteps shape). Both Run
// calls must be found once a's exported names are seeded as foreign.
func TestStartupGuard_CrossPackageControl(t *testing.T) {
	const srcA = `package a

import "github.com/falkcorp/mediacore/health"

type Config struct{ StartupSteps *health.Startup }

func (c *Config) Runner() *health.Startup { return c.StartupSteps }
`
	const srcB = `package b

import "example.com/a"

func f(cfg *a.Config) {
	_ = cfg.StartupSteps.Run(nil, "not-a-row", nil)
	r := cfg.Runner()
	_ = r.Run(nil, "also-not-a-row", nil)
}
`
	fset := token.NewFileSet()
	fa, err := parser.ParseFile(fset, "a.go", srcA, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := parser.ParseFile(fset, "b.go", srcB, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	exported := map[string]map[string]bool{
		"a": exportedStepsNames([]*ast.File{fa}),
		"b": exportedStepsNames([]*ast.File{fb}),
	}
	if !exported["a"]["StartupSteps"] || !exported["a"]["Runner"] {
		t.Fatalf("exported names of a = %v, want StartupSteps and Runner", exported["a"])
	}
	sites := scanPackage(fset, []*ast.File{fb}, foreignFor("b", exported))
	if len(sites) != 2 {
		t.Fatalf("found %d cross-package sites, want 2: %+v", len(sites), sites)
	}
	got := strings.Join(checkSites(sites, []health.StartupStep{{Name: "initializeStore", Class: health.Fatal, Reason: "r"}}), "\n")
	for _, want := range []string{`step "not-a-row" is missing`, `step "also-not-a-row" is missing`} {
		if !strings.Contains(got, want) {
			t.Errorf("checker output lacks %q:\n%s", want, got)
		}
	}
	// Without the foreign seeding the same package yields nothing: this is
	// the blind spot the seeding closes.
	if got := scanPackage(fset, []*ast.File{fb}, nil); len(got) != 0 {
		t.Fatalf("unseeded scan of b found %+v; the control no longer proves the seeding", got)
	}
}
