// file: internal/arch/enqueue_sites_test.go
// guid: 0f6b3a95-d172-4c84-8e29-b5d70c1e4a38

package arch

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/falkcorp/mediacore/archtest"
	"github.com/falkcorp/mediacore/archtest/typedload"
)

// enqueueSites are the files of the root module that enqueue through a
// tasks.RC, with how many Enqueue selections each makes (a call, a method value
// or a method expression: each counts). A run the system started enqueues only
// the kinds its definition declares (tasks.Common.Enqueues), and the kit cell
// internal/taskkit/enqtest is what checks that a body's enqueues are declared;
// the cell sees only the definitions a test hands it. This list is how a NEW
// enqueue site cannot slip past it: a file that starts enqueueing fails here
// until the author adds it, which is the moment to declare the kind in the
// definition's Enqueues and to hand the definition to enqtest.Check from a test
// of its package.
var enqueueSites = map[string]int{
	"internal/plugins/dedup/kinds_chain.go":       3,
	"internal/plugins/maintenance/batch_sweep.go": 1,
	"internal/plugins/maintenance/fix_groups.go":  1,
	"internal/plugins/maintenance/optimize.go":    1,
	"internal/repairs/kinds.go":                   1,
	"internal/server/books_t7_deps.go":            2,
	"internal/server/scan_process.go":             1,
}

const (
	enqtestImport = `"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"`
	tasksPkgPath  = "github.com/falkcorp/mediacore/tasks"
)

// enqueueSelections returns, per file (slash path from root) and tag set, the
// positions of every selection of the method tasks.RC.Enqueue in the root
// module's non-test code, found by type, so a receiver named anything, a method
// value (f := x.Enqueue) and a promoted method are all seen. A selector on an
// interface type whose Enqueue has RC.Enqueue's exact signature counts too: it
// is how an RC is passed around without naming its type. Each tag set of the one
// list (archtest.TagSets) is type-checked over the packages that import core's
// tasks package in that set, because a file behind a build tag is invisible to
// the default load (see tasksImporters).
func enqueueSelections(t *testing.T, root string) map[string]map[token.Position]bool {
	t.Helper()
	found := map[string]map[token.Position]bool{}
	for _, tp := range tasksImporters(t, root) {
		p := tp.pkg
		rcEnqueue := rcEnqueueFunc(p)
		for _, f := range p.Syntax {
			name := p.Fset.File(f.Pos()).Name()
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Enqueue" {
					return true
				}
				if !isRCEnqueue(p.TypesInfo, sel, rcEnqueue) {
					return true
				}
				rel, err := filepath.Rel(root, name)
				if err != nil {
					t.Fatal(err)
				}
				rel = filepath.ToSlash(rel)
				if found[rel] == nil {
					found[rel] = map[token.Position]bool{}
				}
				found[rel][p.Fset.Position(sel.Pos())] = true
				return true
			})
		}
	}
	return found
}

// taggedPackage is one type-checked package of the root module and the tag set
// it was checked under.
type taggedPackage struct {
	set string
	pkg *packages.Package
}

var (
	tasksImportersOnce sync.Once
	tasksImportersPkgs []taggedPackage
	tasksImportersErr  error
)

// tasksImporters is every package of the root module that imports core's tasks
// package, type-checked once per distinct file plan of archtest.TagSets (two sets
// that build the same files of the same packages say nothing new). The load is
// the bulk of a typed guard's time (about 50 of 62 s on the Mac), so the guards
// that read these packages (the enqueue-site list, the second-gate guard) share
// one load per test binary; the packages are only read after it.
func tasksImporters(t *testing.T, root string) []taggedPackage {
	t.Helper()
	tasksImportersOnce.Do(func() {
		tasksImportersPkgs, tasksImportersErr = loadTasksImporters(root)
	})
	if tasksImportersErr != nil {
		t.Fatal(tasksImportersErr)
	}
	return tasksImportersPkgs
}

func loadTasksImporters(root string) ([]taggedPackage, error) {
	var out []taggedPackage
	seenPlans := map[string]bool{}

	// One go list per tag set, all at once: they were the bulk of this test's time
	// when run one after another, and archtest.Load itself fans a multi-set call
	// out the same way. A fixed fan-out over the one tag-set list, not a
	// library-scale loop.
	sets := slices.DeleteFunc(archtest.TagSets(), func(s archtest.TagSet) bool {
		return s.Patterns != nil // the windows bridge: a command with no tasks
	})
	type listing struct {
		pkgs map[string]*archtest.Package
		err  error
	}
	listings := make([]listing, len(sets))
	var wg sync.WaitGroup
	for i, set := range sets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkgs, err := archtest.Load(archtest.LoadOptions{Dir: root, TagSets: []archtest.TagSet{set}})
			listings[i] = listing{pkgs, err}
		}()
	}
	wg.Wait()

	for i, set := range sets {
		if listings[i].err != nil {
			return nil, fmt.Errorf("list the root module under tag set %s: %w", set.Name, listings[i].err)
		}
		listed := listings[i].pkgs
		var patterns []string
		var plan []string
		for path, p := range listed {
			if slices.Contains(p.Imports, tasksPkgPath) {
				patterns = append(patterns, path)
				plan = append(plan, path+"="+strings.Join(p.GoFiles, ","))
			}
		}
		slices.Sort(patterns)
		slices.Sort(plan)
		key := strings.Join(plan, ";")
		if len(patterns) == 0 || seenPlans[key] {
			continue
		}
		seenPlans[key] = true
		env := os.Environ()
		if set.GOOS != "" {
			env = append(env, "GOOS="+set.GOOS)
		}
		if set.CGOEnabled != "" {
			env = append(env, "CGO_ENABLED="+set.CGOEnabled)
		}
		cfg := &packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedTypes |
				packages.NeedSyntax | packages.NeedTypesInfo,
			Dir: root,
			Env: env,
		}
		if len(set.Tags) > 0 {
			cfg.BuildFlags = []string{"-tags=" + strings.Join(set.Tags, ",")}
		}
		pkgs, err := typedload.Load(cfg, patterns...)
		if err != nil {
			return nil, fmt.Errorf("type-check %d packages under tag set %s: %w", len(patterns), set.Name, err)
		}
		for _, p := range pkgs {
			if len(p.Errors) > 0 {
				return nil, fmt.Errorf("tag set %s: %s: %v", set.Name, p.PkgPath, p.Errors[0])
			}
			out = append(out, taggedPackage{set: set.Name, pkg: p})
		}
	}
	return out, nil
}

// rcEnqueueFunc is the method tasks.RC.Enqueue as p sees it (nil when p does
// not reach the tasks package: nothing there can enqueue through an RC).
func rcEnqueueFunc(p *packages.Package) *types.Func {
	var tp *types.Package
	if p.Types != nil && p.Types.Path() == tasksPkgPath {
		tp = p.Types
	}
	for _, imp := range p.Types.Imports() {
		if imp.Path() == tasksPkgPath {
			tp = imp
		}
	}
	if tp == nil {
		return nil
	}
	obj := tp.Scope().Lookup("RC")
	if obj == nil {
		return nil
	}
	m, _, _ := types.LookupFieldOrMethod(types.NewPointer(obj.Type()), true, tp, "Enqueue")
	f, _ := m.(*types.Func)
	return f
}

// isRCEnqueue reports whether sel selects tasks.RC.Enqueue: the method itself
// (whatever the receiver is called, a call or a method value or expression), or
// the Enqueue method of an interface that has its exact signature.
func isRCEnqueue(info *types.Info, sel *ast.SelectorExpr, rc *types.Func) bool {
	if rc == nil {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	if fn == rc || fn.Origin() == rc {
		return true
	}
	if _, iface := s.Recv().Underlying().(*types.Interface); iface {
		return types.Identical(fn.Type().(*types.Signature).Params(), rc.Type().(*types.Signature).Params()) &&
			types.Identical(fn.Type().(*types.Signature).Results(), rc.Type().(*types.Signature).Results())
	}
	return false
}

// TestEnqueueSites_AreTheListedFilesAndEachPackageRunsTheCell fails when a
// non-test file of the root module selects RC.Enqueue and is not in
// enqueueSites (or is, with a different count), when a listed file no longer
// does, and when a listed file's package has no test importing the enqtest cell.
// The scan is by type (see enqueueSelections), so a receiver that is not named
// rc and a method value are seen.
func TestEnqueueSites_AreTheListedFilesAndEachPackageRunsTheCell(t *testing.T) {
	root := repoRootForViper(t)
	found := enqueueSelections(t, root)
	for f, at := range found {
		if want, ok := enqueueSites[f]; !ok || want != len(at) {
			t.Errorf("%s selects RC.Enqueue %d times and enqueueSites lists %d: declare the kind in the definition's Enqueues, hand the definition to enqtest.Check from a test of the package, then list the file", f, len(at), want)
		}
	}
	for f, want := range enqueueSites {
		if len(found[f]) == 0 {
			t.Errorf("%s is listed in enqueueSites (%d selections) but no longer selects RC.Enqueue: remove it", f, want)
			continue
		}
		dir := filepath.Join(root, filepath.Dir(f))
		tests, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
		ran := slices.ContainsFunc(tests, func(p string) bool {
			b, err := os.ReadFile(p)
			return err == nil && strings.Contains(string(b), enqtestImport)
		})
		if !ran {
			t.Errorf("%s's package has no test importing %s: its definitions' enqueues are not checked", f, enqtestImport)
		}
	}
	if len(found) == 0 {
		t.Fatal("no RC.Enqueue selection found in the root module: the scan is broken, not the code")
	}
}
