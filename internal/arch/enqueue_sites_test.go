// file: internal/arch/enqueue_sites_test.go
// version: 0.1.0
// guid: 0f6b3a95-d172-4c84-8e29-b5d70c1e4a38
// last-edited: 2026-11-28

package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// enqueueSites are the files of the root module that call rc.Enqueue, with how
// many calls each makes. A run the system started enqueues only the kinds its
// definition declares (tasks.Common.Enqueues), and the kit cell
// internal/taskkit/enqtest is what checks that a body's enqueues are declared; the
// cell sees only the definitions a test hands it. This list is how a NEW
// enqueue site cannot slip past it: a file that starts calling rc.Enqueue
// fails here until the author adds it, which is the moment to declare the kind
// in the definition's Enqueues and to hand the definition to enqtest.Check from
// a test of its package.
var enqueueSites = map[string]int{
	"internal/plugins/dedup/kinds_chain.go":       3,
	"internal/plugins/maintenance/batch_sweep.go": 1,
	"internal/plugins/maintenance/optimize.go":    1,
}

const enqtestImport = `"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"`

// TestEnqueueSites_AreTheListedFilesAndEachPackageRunsTheCell fails when a
// non-test file of the root module calls rc.Enqueue and is not in enqueueSites
// (or is, with a different count), when a listed file no longer does, and when
// a listed file's package has no test importing the enqtest cell.
func TestEnqueueSites_AreTheListedFilesAndEachPackageRunsTheCell(t *testing.T) {
	root := repoRootForViper(t)
	found := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			switch {
			case rel == "core", rel == "web": // their own modules
				return filepath.SkipDir
			case d.Name() == ".git", d.Name() == "node_modules", d.Name() == "vendor", d.Name() == ".worktrees":
				return filepath.SkipDir
			}
			if path != root {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil { // a nested module
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			t.Errorf("parse %s: %v", path, perr)
			return nil
		}
		// pkg/ops is HEAD's own run library with its own RC (a pipeline's stage
		// start, no definition of the app uses it): only a file that works with
		// the executor's tasks package can be calling tasks.RC.Enqueue.
		if !slices.ContainsFunc(f.Imports, func(i *ast.ImportSpec) bool { return i.Path.Value == `"github.com/falkcorp/mediacore/tasks"` }) {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Enqueue" {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "rc" {
				rel, _ := filepath.Rel(root, path)
				found[filepath.ToSlash(rel)]++
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for f, n := range found {
		if want, ok := enqueueSites[f]; !ok || want != n {
			t.Errorf("%s calls rc.Enqueue %d times and enqueueSites lists %d: declare the kind in the definition's Enqueues, hand the definition to enqtest.Check from a test of the package, then list the file", f, n, want)
		}
	}
	for f, want := range enqueueSites {
		if found[f] == 0 {
			t.Errorf("%s is listed in enqueueSites (%d calls) but no longer calls rc.Enqueue: remove it", f, want)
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
}
