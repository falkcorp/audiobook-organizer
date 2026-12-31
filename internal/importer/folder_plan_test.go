// file: internal/importer/folder_plan_test.go
// guid: 788bb726-031e-47f0-9275-8b8dc65e5474

package importer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// PlanFolder names the book ImportFolder then makes, and makes none itself.
func TestPlanFolder_IsWhatImportFolderMakes(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", "Chapter 2.mp3", "Chapter 10.mp3")
	e.tags(map[string]metadata.Metadata{"Chapter 2.mp3": chapterTag("Two", 2, 10), "Chapter 10.mp3": chapterTag("Ten", 10, 10)})
	plan, err := e.svc.PlanFolder(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if n := e.bookCount(); n != 0 {
		t.Fatalf("planning made %d books", n)
	}
	res, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir, Expect: plan.Print})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range res.Files {
		names = append(names, f.FileName)
	}
	if plan.Folder != e.real(dir) || plan.Title != res.Title || plan.Author != "Alfred Pennyworth" || !slices.Equal(plan.Files, names) || plan.Bytes == 0 {
		t.Errorf("plan %+v, import %q %v", plan, res.Title, names)
	}
	if _, err := e.svc.PlanFolder(context.Background(), dir); !errors.As(err, new(*FolderAlreadyImportedError)) {
		t.Errorf("a folder in the library: %v", err)
	}
}

func TestImportFolder_RefusesFilesThatChangedSinceThePlan(t *testing.T) {
	e := newFolderEnv(t)
	dir, paths := e.folder("Hush", "a.mp3")
	e.tags(map[string]metadata.Metadata{})
	plan := func() string {
		p, err := e.svc.PlanFolder(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return p.Print
	}
	for name, change := range map[string]func() error{
		"another file": func() error { return os.WriteFile(filepath.Join(dir, "z.mp3"), []byte("audio"), 0o644) },
		"a new time":   func() error { return os.Chtimes(paths[0], time.Now(), time.Now().Add(-time.Hour)) },
		"another size": func() error { return os.WriteFile(paths[0], []byte("other audio, longer"), 0o644) },
	} {
		print := plan()
		if err := change(); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir, Expect: print}); !errors.Is(err, ErrFolderChanged) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if n := e.bookCount(); n != 0 {
		t.Errorf("%d books were made", n)
	}
}

func TestPlanFolder_Refusals(t *testing.T) {
	e := newFolderEnv(t)
	e.tags(map[string]metadata.Metadata{})
	nested, _ := e.folder("nested", "disc 1/a.mp3")
	empty, _ := e.folder("empty")
	_, files := e.folder("plain", "a.mp3")
	linked, _ := e.folder("linked", "b.mp3")
	if err := os.Symlink(files[0], filepath.Join(linked, "a.mp3")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]error{nested: ErrFolderNestedAudio, empty: ErrFolderNoAudio, linked: ErrFolderBadLink,
		files[0]: ErrFolderNotDirectory, filepath.Join(e.root, "gone"): fs.ErrNotExist, t.TempDir(): roots.ErrPathNotAllowed} {
		if _, err := e.svc.PlanFolder(context.Background(), path); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", filepath.Base(path), err, want)
		}
	}
}
