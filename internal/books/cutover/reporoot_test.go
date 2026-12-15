// file: internal/books/cutover/reporoot_test.go
// guid: a6231f04-cfb4-4901-b1b7-54a9a416b151

package cutover

import (
	"os"
	"path/filepath"
	"testing"
)

// repoRoot is the module root above the test's directory.
func repoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "internal", "books")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no module root above the test's directory")
		}
		dir = parent
	}
}
