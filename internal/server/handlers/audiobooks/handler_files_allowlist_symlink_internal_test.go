// file: internal/server/handlers/audiobooks/handler_files_allowlist_symlink_internal_test.go
// guid: 464565f5-dad9-4607-97d7-642de139ad4d

package audiobookshandler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
)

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
	exit := filepath.Join(lib, "Exit")
	if err := os.Symlink(outsideDir, exit); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	roots.AddImportRootForTest(t, lib, "Gotham Library")

	for p, want := range map[string]bool{
		filepath.Join(lib, "Batman Year One"):    true,
		filepath.Join(lib, "Nobody", "Year Two"): true,
		exit:                                     false,
		filepath.Join(exit, "Year Two"):          false,
		filepath.Join(outsideDir, "Arkham"):      false,
	} {
		if got := relocateTargetAllowed(p); got != want {
			t.Errorf("relocateTargetAllowed(%q) = %v, want %v", p, got, want)
		}
	}
}
