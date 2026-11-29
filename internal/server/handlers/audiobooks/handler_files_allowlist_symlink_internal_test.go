// file: internal/server/handlers/audiobooks/handler_files_allowlist_symlink_internal_test.go
// version: 1.0.0
// guid: 464565f5-dad9-4607-97d7-642de139ad4d
// last-edited: 2026-11-29

package audiobookshandler

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

// importPathsStore is an AudiobooksStore whose only working method is the
// GetAllImportPaths that relocateTargetAllowed reads through a type assertion.
type importPathsStore struct {
	AudiobooksStore
	paths []database.ImportPath
}

func (s importPathsStore) GetAllImportPaths() ([]database.ImportPath, error) { return s.paths, nil }

// A relocate target is held to the allow-list as it is on disk: a path under
// an allowed folder that is a link out is refused, one that is not there yet
// is judged through its nearest existing parent.
func TestRelocateTargetAllowed_ResolvesLinks(t *testing.T) {
	lib, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ips := []database.ImportPath{{Path: lib}}
	if fileops.IsAllowedPath(outsideDir, ips) {
		t.Skipf("TMPDIR %q is under a default allow-list prefix, so nothing is outside it", outsideDir)
	}
	exit := filepath.Join(lib, "Exit")
	if err := os.Symlink(outsideDir, exit); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	st := importPathsStore{paths: ips}

	for p, want := range map[string]bool{
		filepath.Join(lib, "Batman Year One"):    true,
		filepath.Join(lib, "Nobody", "Year Two"): true,
		exit:                                     false,
		filepath.Join(exit, "Year Two"):          false,
		filepath.Join(outsideDir, "Arkham"):      false,
	} {
		if got := relocateTargetAllowed(st, p); got != want {
			t.Errorf("relocateTargetAllowed(%q) = %v, want %v", p, got, want)
		}
	}
}
