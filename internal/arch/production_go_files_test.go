// file: internal/arch/production_go_files_test.go
// guid: 4402482e-bb4c-4cf0-8777-9a795f373417

package arch

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// spells reports whether src holds one of names. A guard that looks for an
// identifier parses only the files that spell it: Go has no other spelling, and
// parsing the whole tree under -race costs each guard 7 to 10 seconds.
func spells(src []byte, names ...string) bool {
	for _, n := range names {
		if bytes.Contains(src, []byte(n)) {
			return true
		}
	}
	return false
}

// spellsAny is spells over a set's names.
func spellsAny(src []byte, names map[string]bool) bool {
	for n := range names {
		if spells(src, n) {
			return true
		}
	}
	return false
}

// productionGoFiles is every non-test Go file of the module, path relative to the
// repository root (slash-separated) to source: the input of the guards that read
// the syntax of the whole tree.
func productionGoFiles(t *testing.T) map[string][]byte {
	t.Helper()
	root := repoRoot(t)
	skip := map[string]bool{
		".git": true, "node_modules": true, "web": true, ".worktrees": true,
		"third_party": true, ".standards": true, "vendor": true, "testdata": true,
	}
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
