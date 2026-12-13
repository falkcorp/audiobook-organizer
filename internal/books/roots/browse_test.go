// file: internal/books/roots/browse_test.go
// guid: 1f4b8e36-6c2a-4d7e-8a90-5e3d2c1b0f44

package roots_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/mediacore/library"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
)

func mkdir(t *testing.T, base, rel string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(base, rel), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAllowedPath_ResolvesUnderBooksRootsOnly(t *testing.T) {
	rg := newRig(t, nil)
	mkdir(t, rg.libDir, "Year One")
	p, err := roots.AllowedPath(rg.books, filepath.Join(rg.libDir, "Year One"))
	if err != nil || p != (library.Path{Root: "books-library", Rel: "Year One"}) {
		t.Fatalf("AllowedPath under the library = %+v, %v", p, err)
	}
	if p, err := roots.AllowedPath(rg.books, filepath.Join(rg.arkham, "Hush", "..", "Hush")); err != nil || p.Root != "import-1" || p.Rel != "Hush" {
		t.Errorf("AllowedPath is lexically cleaned: %+v, %v", p, err)
	}
	for name, abs := range map[string]string{
		"another module's root": filepath.Join(rg.tvDir, "Pilot"),
		"under no root":         "/etc/passwd",
		"empty":                 "",
		"relative":              "Year One",
		"relative with dots":    filepath.Join("..", filepath.Base(rg.libDir)),
	} {
		_, err := roots.AllowedPath(rg.books, abs)
		if name != "empty" && !errors.Is(err, roots.ErrPathNotAllowed) { // relative paths are refused, never resolved against the cwd
			t.Errorf("%s: AllowedPath = %v; want ErrPathNotAllowed", name, err)
		}
		if name == "empty" && err == nil {
			t.Errorf("%s: AllowedPath accepted it", name)
		}
	}
	// The refusal carries library's reason as well.
	if _, err := roots.AllowedPath(rg.books, "/etc/passwd"); !errors.Is(err, library.ErrNotUnderRoot) {
		t.Errorf("AllowedPath outside every root = %v; want library.ErrNotUnderRoot wrapped", err)
	}
}

func TestExclusion_CreateListRemoveThroughTheConfinedFS(t *testing.T) {
	rg := newRig(t, nil)
	mkdir(t, rg.libDir, "Year One/Book One")
	year := library.Path{Root: "books-library", Rel: "Year One"}
	book := library.Path{Root: "books-library", Rel: "Year One/Book One"}

	if ex, err := roots.Excluded(rg.books, year); err != nil || ex {
		t.Fatalf("Excluded before = %v, %v", ex, err)
	}
	if err := roots.CreateExclusion(rg.books, year); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(rg.libDir, "Year One", roots.ExclusionMarker)); err != nil {
		t.Errorf("the marker is not on disk where HEAD put it: %v", err)
	}
	if err := roots.CreateExclusion(rg.books, year); err != nil {
		t.Errorf("CreateExclusion twice = %v; want idempotent", err)
	}
	if ex, err := roots.Excluded(rg.books, year); err != nil || !ex {
		t.Fatalf("Excluded after CreateExclusion = %v, %v", ex, err)
	}
	if ex, err := roots.Excluded(rg.books, book); err != nil || ex {
		t.Fatalf("a child of an excluded directory = %v, %v; the marker is per directory", ex, err)
	}
	if err := roots.RemoveExclusion(rg.books, year); err != nil {
		t.Fatal(err)
	}
	if err := roots.RemoveExclusion(rg.books, year); !errors.Is(err, roots.ErrExclusionNotFound) {
		t.Errorf("RemoveExclusion twice = %v; want ErrExclusionNotFound", err)
	}
	if ex, _ := roots.Excluded(rg.books, year); ex {
		t.Error("still excluded after RemoveExclusion")
	}
}

func TestExclusion_TheRootItselfAndRefusals(t *testing.T) {
	rg := newRig(t, nil)
	rootDir := library.Path{Root: "books-library"}
	if err := roots.CreateExclusion(rg.books, rootDir); err != nil {
		t.Fatalf("exclusion at the root: %v", err)
	}
	if ex, err := roots.Excluded(rg.books, rootDir); err != nil || !ex {
		t.Errorf("Excluded at the root = %v, %v", ex, err)
	}
	if err := os.WriteFile(filepath.Join(rg.libDir, "cover.jpg"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := roots.CreateExclusion(rg.books, library.Path{Root: "books-library", Rel: "cover.jpg"}); !errors.Is(err, roots.ErrNotDirectory) {
		t.Errorf("exclusion on a file = %v; want ErrNotDirectory", err)
	}
	if err := roots.CreateExclusion(rg.books, library.Path{Root: "books-library", Rel: "Nope"}); err == nil {
		t.Error("exclusion on a missing directory succeeded")
	}
	// Another module's root is not readable by books at all.
	if err := roots.CreateExclusion(rg.books, library.Path{Root: "tv-library"}); !errors.Is(err, library.ErrNotReadable) {
		t.Errorf("exclusion in tv's root = %v; want ErrNotReadable", err)
	}
}

// probeFS is a RootFS whose Stat is the test's: it fails the name it is told
// to and finds the markers it holds.
type probeFS struct {
	library.RootFS
	excluded map[string]bool
	failOn   string
}

func (p *probeFS) Stat(name string) (fs.FileInfo, error) {
	switch {
	case name == p.failOn:
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
	case p.excluded[name]:
		return nil, nil
	}
	return nil, fs.ErrNotExist
}

type probeSource struct {
	roots.PathSource
	fs *probeFS
}

func (s probeSource) FS(library.RootID) (library.RootFS, error) { return s.fs, nil }

// TestExcluded_UnreadableMarkerIsAnError: a permission error is an error,
// never "not excluded" (a directory whose marker cannot be checked must not be
// scanned as if it had none).
func TestExcluded_UnreadableMarkerIsAnError(t *testing.T) {
	pfs := &probeFS{excluded: map[string]bool{}, failOn: "Author 17/" + roots.ExclusionMarker}
	if ex, err := roots.Excluded(probeSource{fs: pfs}, library.Path{Root: "books-library", Rel: "Author 17"}); !errors.Is(err, fs.ErrPermission) || ex {
		t.Errorf("Excluded with an unreadable marker = %v, %v", ex, err)
	}
}

// StatAllowed gates a host path like AllowedPath and stats it through its
// root's confined filesystem: a file under a root answers its cleaned path, a
// missing one fs.ErrNotExist, a path under no root ErrPathNotAllowed before
// anything is stat'ed, and a nil Service refuses.
func TestStatAllowed_StatsThroughTheConfinedFS(t *testing.T) {
	rg := newRig(t, nil)
	mkdir(t, rg.libDir, "Year One")
	file := filepath.Join(rg.libDir, "Year One", "book.m4b")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := roots.NewService(nil, nil, nil, rg.books)
	got, fi, err := svc.StatAllowed(filepath.Join(rg.libDir, "Year One", ".", "book.m4b"))
	if err != nil || got != file || fi == nil || fi.Size() != 1 {
		t.Fatalf("StatAllowed of a file under the library = %q, %v, %v", got, fi, err)
	}
	if _, _, err := svc.StatAllowed(filepath.Join(rg.libDir, "Year One", "missing.m4b")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("StatAllowed of a missing file = %v; want fs.ErrNotExist", err)
	}
	if _, _, err := svc.StatAllowed("/etc/passwd"); !errors.Is(err, roots.ErrPathNotAllowed) {
		t.Errorf("StatAllowed outside every root = %v; want ErrPathNotAllowed", err)
	}
	var none *roots.Service
	if _, _, err := none.StatAllowed(file); !errors.Is(err, roots.ErrPathNotAllowed) {
		t.Errorf("a nil Service's StatAllowed = %v; want ErrPathNotAllowed", err)
	}
}
