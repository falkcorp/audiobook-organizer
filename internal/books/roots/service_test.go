// file: internal/books/roots/service_test.go
// guid: 9a4d1f83-6c2e-4b70-a5e8-3f0b7d2c6e19

package roots_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// TestServiceImportRootLifecycle (R19): an import root added through the
// service is a core.library.roots entry with a rootscan row, listed with
// HEAD's import-path fields, gates paths under it, records a scan, and is gone
// with its row after Remove.
func TestServiceImportRootLifecycle(t *testing.T) {
	ctx := context.Background()
	tr := roots.InstallForTest(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ir, err := roots.Installed().Add(ctx, roots.TestActor, dir, "Arkham intake", true)
	if err != nil {
		t.Fatal(err)
	}
	if ir.ID != 1 || ir.RootID != "import-1" || ir.Path != dir || !ir.Enabled || ir.CreatedAt.IsZero() {
		t.Fatalf("added %+v", ir)
	}
	if _, err := tr.Add(ctx, roots.TestActor, dir, "again", true); !errors.Is(err, roots.ErrDuplicatePath) {
		t.Fatalf("a second root on the path: %v, want ErrDuplicatePath", err)
	}
	if got, err := tr.AllowedPath(filepath.Join(dir, "Joker", "book.m4b")); err != nil || got != filepath.Join(dir, "Joker", "book.m4b") {
		t.Fatalf("AllowedPath under the root: %q %v", got, err)
	}
	if _, err := tr.AllowedPath("/etc/passwd"); !errors.Is(err, roots.ErrPathNotAllowed) {
		t.Fatalf("AllowedPath outside every root: %v", err)
	}
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	if err := tr.RecordScan(ctx, 1, 42, at); err != nil {
		t.Fatal(err)
	}
	got, err := tr.ByID(ctx, 1)
	if err != nil || got.BookCount != 42 || got.LastScan == nil || !got.LastScan.Equal(at) {
		t.Fatalf("after RecordScan: %+v %v", got, err)
	}
	if err := tr.Remove(ctx, roots.TestActor, 1); err != nil {
		t.Fatal(err)
	}
	if all, err := tr.List(ctx); err != nil || len(all) != 0 {
		t.Fatalf("after Remove: %+v %v", all, err)
	}
	if err := tr.Remove(ctx, roots.TestActor, 1); !errors.Is(err, roots.ErrNoSuchRoot) {
		t.Fatalf("a second Remove: %v, want ErrNoSuchRoot", err)
	}
	// The next root takes n above every registered root and rootscan row; with
	// both gone, n is free again (HEAD's counter:import_path is retired).
	if ir, err := tr.Add(ctx, roots.TestActor, dir, "Crime Alley", false); err != nil || ir.ID != 1 || ir.Enabled {
		t.Fatalf("re-add: %+v %v", ir, err)
	}
}

// TestNilServiceIsEmptyAndFailsClosed: with no service installed a read is
// empty, a write ErrNotInstalled, and every path refused.
func TestNilServiceIsEmptyAndFailsClosed(t *testing.T) {
	var s *roots.Service
	if all, err := s.List(context.Background()); all != nil || err != nil {
		t.Fatalf("List: %v %v", all, err)
	}
	if _, err := s.Add(context.Background(), roots.TestActor, "/x", "x", true); !errors.Is(err, roots.ErrNotInstalled) {
		t.Fatalf("Add: %v", err)
	}
	if _, err := s.AllowedPath("/home/bruce"); !errors.Is(err, roots.ErrPathNotAllowed) {
		t.Fatalf("AllowedPath: %v", err)
	}
}

// core.library.roots is protect admin: an add or a remove written as an actor
// that is not an interactive admin is refused by config, and nothing is
// registered.
func TestServiceWritesAsTheCallersActor(t *testing.T) {
	tr := roots.InstallForTest(t)
	ctx := context.Background()
	dir := t.TempDir()
	editor := coreconfig.Actor{Subject: "user:selina", Interactive: true, Can: func(p string) bool { return p != "core:admin" }}
	if _, err := tr.Add(ctx, editor, dir, "Catwoman", true); err == nil {
		t.Fatal("a non-admin actor added an import root")
	}
	if all, err := tr.List(ctx); err != nil || len(all) != 0 {
		t.Fatalf("List after the refused add: %v %v", all, err)
	}
	ir, err := tr.Add(ctx, roots.TestActor, dir, "Catwoman", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Remove(ctx, editor, ir.ID); err == nil {
		t.Fatal("a non-admin actor removed an import root")
	}
}

// TestAddAcceptsAnyExistingDirectory (ruling R23): adding an import root is
// not gated by books' library scope. The root being added defines scope, so
// any existing directory an admin names is accepted: one outside every
// root, one nested under another import root, one under the library root,
// and one reached through a symlink. Each then gates the paths under it. A
// path that does not exist is still stored, as HEAD stored it, and stays
// refused by the gate until it resolves (library registers it disabled).
func TestAddAcceptsAnyExistingDirectory(t *testing.T) {
	ctx := context.Background()
	tr := roots.InstallForTest(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(base, "library")
	outside := filepath.Join(base, "media", "downloads")
	nested := filepath.Join(outside, "audiobooks")
	underLib := filepath.Join(lib, "incoming")
	target := filepath.Join(base, "mnt", "wayne-manor")
	link := filepath.Join(base, "home", "bruce", "intake")
	for _, d := range []string{lib, nested, underLib, target, filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	tr.SetLibraryRootForTest(t, lib)
	for _, dir := range []string{outside, nested, underLib, link} {
		file := filepath.Join(dir, "Joker", "book.m4b")
		if _, err := tr.AllowedPath(file); dir != underLib && dir != nested && !errors.Is(err, roots.ErrPathNotAllowed) {
			t.Fatalf("%s is in scope before it was added: %v", dir, err)
		}
		ir, err := tr.Add(ctx, roots.TestActor, dir, filepath.Base(dir), true)
		if err != nil {
			t.Fatalf("Add(%s): %v", dir, err)
		}
		if ir.Disabled != nil {
			t.Fatalf("Add(%s): the root is disabled: %v", dir, ir.Disabled)
		}
		if _, err := tr.AllowedPath(file); err != nil {
			t.Fatalf("AllowedPath under the added root %s: %v", dir, err)
		}
	}
	missing := filepath.Join(base, "missing")
	ir, err := tr.Add(ctx, roots.TestActor, missing, "missing", true)
	if err != nil {
		t.Fatalf("Add of a path that does not exist (HEAD stored it): %v", err)
	}
	if ir.Disabled == nil {
		t.Error("a root that does not resolve is registered enabled")
	}
	if _, err := tr.AllowedPath(filepath.Join(missing, "x.m4b")); !errors.Is(err, roots.ErrPathNotAllowed) {
		t.Errorf("a path under an unresolved root passes the gate: %v", err)
	}
}
