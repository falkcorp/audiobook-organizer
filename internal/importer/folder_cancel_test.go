// file: internal/importer/folder_cancel_test.go
// version: 1.0.0
// guid: 3c8f1a52-7d46-4e0b-9a1d-52f6b8e4c7a3
// last-edited: 2026-12-04

package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// A request cancelled after the folder's files were grouped (during the
// metadata assembly's tag read, which takes no context) must create no book and
// no book_file rows, and must report the cancellation.
func TestImportFolder_CancelDuringTheTagReadCreatesNothing(t *testing.T) {
	// Pass 1 counts the tag reads made up to the importer's duplicate check,
	// which runs right after the metadata assembly: the last of them is the
	// assembly's. (The create step reads tags too, so the whole import's count
	// would not do.)
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", chapterNames(3)...)
	var calls atomic.Int64
	var total int64
	metadata.SetMetadataExtractor(countingExtractor{calls: &calls, tags: tagExtractor{}})
	svc1 := NewImportService(&afterCheckStore{Store: e.store, dir: e.real(dir), hook: func() { total = calls.Load() }})
	if _, err := svc1.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir}); err != nil {
		t.Fatalf("counting import: %v", err)
	}
	if total == 0 {
		t.Fatal("the import read no tags before its duplicate check; the test would prove nothing")
	}

	// Pass 2, an identical empty library: cancel inside the last tag read, which
	// is the assembly's, so the cancel lands after the grouping's own check.
	e2 := newFolderEnv(t)
	dir2, _ := e2.folder("Hush", chapterNames(3)...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls.Store(0)
	metadata.SetMetadataExtractor(countingExtractor{calls: &calls, tags: tagExtractor{}, cancelAt: total, cancel: cancel})

	_, err := e2.svc.ImportFolder(ctx, &ImportFolderRequest{FolderPath: dir2})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if n := e2.bookCount(); n != 0 {
		t.Errorf("a cancelled import created %d book(s)", n)
	}
	assertNoBookFileRows(t, e2, dir2)
}

// A request cancelled after the importer's duplicate check, before its create
// (the window a slow store or a held path stripe opens), must not create the
// book.
func TestImportFolder_CancelBeforeTheCreateCreatesNothing(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Knightfall", chapterNames(3)...)
	realDir := e.real(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewImportService(&afterCheckStore{Store: e.store, dir: realDir, hook: cancel})

	_, err := svc.ImportFolder(ctx, &ImportFolderRequest{FolderPath: dir})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if n := e.bookCount(); n != 0 {
		t.Errorf("a cancelled import created %d book(s)", n)
	}
	assertNoBookFileRows(t, e, dir)
}

func assertNoBookFileRows(t *testing.T, e *folderEnv, dir string) {
	t.Helper()
	real := e.real(dir)
	entries, err := os.ReadDir(real)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		rows, err := e.store.BookFilesAtPath(filepath.Join(real, ent.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Errorf("%s has %d book_file row(s) after a cancelled import", ent.Name(), len(rows))
		}
	}
}

// countingExtractor serves tag readings, counts them, and cancels a context at
// the cancelAt-th read (never when zero).
type countingExtractor struct {
	calls    *atomic.Int64
	tags     tagExtractor
	cancelAt int64
	cancel   context.CancelFunc
}

func (c countingExtractor) ExtractMetadata(p string) (metadata.Metadata, error) {
	n := c.calls.Add(1)
	if c.cancelAt != 0 && n == c.cancelAt {
		c.cancel()
	}
	return c.tags.ExtractMetadata(p)
}

// listFolderAudio takes a cancelled context and stops: no listing, the
// cancellation as the error.
func TestListFolderAudio_CancelledContextStops(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", chapterNames(3)...)
	if err := os.MkdirAll(filepath.Join(dir, "extras", "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	files, nested, err := listFolderAudio(ctx, e.real(dir), config.SupportedExtensionSet(),
		func(string) bool { return true }, appdirs.Current(), scanner.MaxFolderBookFiles)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v (files %v, nested %q)", err, files, nested)
	}
}

// The listing stops at the first file past the cap, with the same refusal the
// import gives, and does not claim a count of the folder.
func TestListFolderAudio_StopsPastTheCap(t *testing.T) {
	e := newFolderEnv(t)
	names := make([]string, scanner.MaxFolderBookFiles+40)
	for i := range names {
		names[i] = fmt.Sprintf("%04d.mp3", i)
	}
	dir, _ := e.folder("Whole Shelf", names...)
	files, _, err := listFolderAudio(context.Background(), e.real(dir), config.SupportedExtensionSet(),
		func(string) bool { return true }, appdirs.Current(), scanner.MaxFolderBookFiles)
	if !errors.Is(err, ErrFolderTooManyFiles) {
		t.Fatalf("want ErrFolderTooManyFiles, got %v", err)
	}
	if files != nil {
		t.Errorf("a refused listing returned %d files", len(files))
	}
}

// A context cancelled after the top-level read, while sub-folders are still to
// be searched, stops the walk. The cancel is fired from the allow-list check of
// a linked sub-folder, which runs after the context's last top-level check and
// before the walk.
func TestListFolderAudio_CancelBeforeTheSubfolderWalkStops(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", chapterNames(2)...)
	target := filepath.Join(e.root, "elsewhere")
	if err := os.MkdirAll(filepath.Join(target, "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, err := listFolderAudio(ctx, e.real(dir), config.SupportedExtensionSet(),
		func(string) bool { cancel(); return true }, appdirs.Current(), scanner.MaxFolderBookFiles)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}
