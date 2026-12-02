// file: core/archtest/testsupport.go
// version: 1.0.1
// guid: 36bf7c73-6249-49ca-b278-d8e11cfe3605
// last-edited: 2026-12-02

package archtest

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// CoreTestSupport reports whether rel, a package path relative to the core
// module root, is one of 03 R4's test-support packages: coretest and archtest
// and their sub-packages, every <pkg>/<pkg>test conformance suite (e.g.
// tasks/taskstest, storage/index/indextest), and every package below such a
// suite (tasks/taskstest/parity, tasks/taskstest/schedule: part of the suite,
// they import its fixtures and name an app's scopes). Only test binaries link
// them. The layering table (core/internal/archtest_layers_test.go), the guards
// that exempt test-only code (guards.CoreScopesOnly) and the walks that skip it
// (NoLoweredHashCost) share this one rule, so a package that is test support
// for one is test support for all of them.
func CoreTestSupport(rel string) bool {
	for dir := rel; dir != "" && dir != "."; dir = path.Dir(dir) {
		if isTestSupportRoot(dir) {
			return true
		}
	}
	return false
}

// isTestSupportRoot reports whether dir is itself a test-support root:
// coretest or archtest (their sub-packages are found by the walk up in
// CoreTestSupport) or a <pkg>/<pkg>test suite directory.
func isTestSupportRoot(dir string) bool {
	if dir == "coretest" || dir == "archtest" {
		return true
	}
	if i := strings.LastIndex(dir, "/"); i > 0 {
		parent, last := dir[:i], dir[i+1:]
		return last == parent[strings.LastIndex(parent, "/")+1:]+"test"
	}
	return false
}

// moduleSourceFiles returns the absolute paths of every non-test Go file of
// the module rooted at root, whatever its build tags: it walks the
// directories, as the go tool lays out packages, and reads no build
// constraint. It skips testdata, vendor and node_modules directories, hidden
// and underscore directories, nested modules (a directory below root holding
// a go.mod), and every directory whose path relative to root testSupport
// reports (nil: none) along with its sub-directories.
func moduleSourceFiles(root string, testSupport func(rel string) bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == root {
				return nil
			}
			name := d.Name()
			if name == "testdata" || name == "vendor" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return fs.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return fs.SkipDir
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if testSupport != nil && testSupport(filepath.ToSlash(rel)) {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			out = append(out, path)
		}
		return nil
	})
	return out, err
}

// resolveRoot returns dir made absolute with its symlinks resolved.
func resolveRoot(dir string) (string, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(root)
}
