// file: internal/arch/legacybackup_testonly_test.go
// version: 1.0.0
// guid: 47143461-a529-402b-bb2b-625ac0b70a3a
// last-edited: 2026-12-08

package arch

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestLegacyBackupWriterIsTestOnly pins that HEAD's backup writer stays
// fixture code. internal/testutil/legacybackup holds it since the F8 backup
// flip (F8-04a), when the pre-organize backup moved to core's
// Deps.Backup.Ensure. scripts/deadcode-ratchet.py skips testutil packages, so
// a production import would bring the legacy-abo/0 writer back into the
// binary with no other gate noticing: only _test.go files may import it.
func TestLegacyBackupWriterIsTestOnly(t *testing.T) {
	root := repoRoot(t)
	const pkg = modulePath + "/internal/testutil/legacybackup"
	var hits []string
	files := 0
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", "testdata", "vendor", ".worktrees", ".git", "web", "core":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "internal/testutil/legacybackup/") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		files++
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == pkg {
				hits = append(hits, rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 500 {
		t.Fatalf("scanned only %d files; the walk is broken", files)
	}
	for _, h := range hits {
		t.Errorf("%s imports %s outside a _test.go file: the legacy writer is test fixture code", h, pkg)
	}
}
