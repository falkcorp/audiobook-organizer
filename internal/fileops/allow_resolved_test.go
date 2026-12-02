// file: internal/fileops/allow_resolved_test.go
// version: 1.0.0
// guid: fe4a9da8-c6b4-4a6a-9a14-3a803c38be5c
// last-edited: 2026-11-29

package fileops

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// IsAllowedResolvedPath judges a path whose symlinks are resolved against an
// allow-list whose entries are resolved too.
func TestIsAllowedResolvedPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realLib := filepath.Join(base, "pool", "library")
	elsewhere := filepath.Join(base, "elsewhere")
	for _, d := range []string{realLib, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkLib := filepath.Join(base, "library")
	if err := os.Symlink(realLib, linkLib); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The allow-list names only the link.
	paths := []database.ImportPath{{Path: linkLib}}

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"a real path under the linked root", filepath.Join(realLib, "Hush"), true},
		{"the linked root's target itself", realLib, true},
		{"a path outside every entry", filepath.Join(elsewhere, "Hush"), false},
		{"a sibling that only shares a name prefix", realLib + "2", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAllowedResolvedPath(tc.path, paths); got != tc.want {
				t.Errorf("IsAllowedResolvedPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
	// IsAllowedPath judges the spelling too (checkAllowed's lexical half), so it
	// admits the link's spelling and refuses the real path the allow-list never
	// names: the reason the resolved one exists.
	if !IsAllowedPath(filepath.Join(linkLib, "Hush"), paths) || IsAllowedPath(filepath.Join(realLib, "Hush"), paths) {
		t.Error("IsAllowedPath changed: it must admit the allow-listed spelling and refuse a real path spelled outside it")
	}
}
