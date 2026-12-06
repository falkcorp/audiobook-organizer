// file: internal/importer/folder_links_test.go
// version: 1.0.0
// guid: 4e29cafd-d470-40d3-a54d-f2a83b3ced90
// last-edited: 2026-11-29

package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// The allow-list check is lexical, so a link inside an allowed directory that
// points out of it is the way past it. These cells hold the import to the
// RESOLVED paths, and the duplicate guard to every spelling of a path.

// outsideFolder is a real folder with audio that is NOT in the allow-list.
func outsideFolder(t *testing.T, names ...string) (string, []string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, len(names))
	for i, n := range names {
		paths[i] = filepath.Join(dir, n)
		if err := os.WriteFile(paths[i], []byte("outside "+n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, paths
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestImportFolder_ALinkedFolderOutOfTheAllowListIsRefused(t *testing.T) {
	e := newFolderEnv(t)
	outside, _ := outsideFolder(t, "01.mp3", "02.mp3")
	alias := filepath.Join(e.root, "Hush")
	link(t, outside, alias)
	e.tags(map[string]metadata.Metadata{})

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: alias})
	if !errors.Is(err, fileops.ErrPathNotAllowed) {
		t.Fatalf("want ErrPathNotAllowed, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

func TestImportFolder_ALinkedFileOutOfTheAllowListRefusesTheWholeImport(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", "01.mp3", "03.mp3")
	_, outside := outsideFolder(t, "02.mp3")
	link(t, outside[0], filepath.Join(dir, "02.mp3"))
	e.tags(map[string]metadata.Metadata{})

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if !errors.Is(err, ErrFolderBadLink) {
		t.Fatalf("want ErrFolderBadLink, got %v", err)
	}
	if !strings.Contains(err.Error(), "02.mp3") {
		t.Errorf("the refusal should name the entry: %v", err)
	}
	if strings.Contains(err.Error(), filepath.Dir(outside[0])) {
		t.Errorf("the refusal leaks the link's target: %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s); it must not import the files that were fine", e.bookCount())
	}
}

func TestImportFolder_ALinkedFolderOutOfTheAllowListInsideTheFolderIsRefused(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", "01.mp3", "02.mp3")
	outside, _ := outsideFolder(t, "x.mp3")
	link(t, outside, filepath.Join(dir, "Bonus"))
	e.tags(map[string]metadata.Metadata{})

	if _, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir}); !errors.Is(err, fileops.ErrPathNotAllowed) {
		t.Fatalf("want ErrPathNotAllowed, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

// A file link is refused even when its target is inside the allow-list: the row
// would store the link's path, and a link can be re-pointed after the check, so
// every later reader would follow it wherever it then leads. Nothing is stored.
func TestImportFolder_ALinkedFileInsideTheAllowListIsRefused(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", "01.mp3", "03.mp3")
	_, shelf := e.folder("Shelf", "real02.mp3")
	link(t, shelf[0], filepath.Join(dir, "02.mp3"))
	e.tags(map[string]metadata.Metadata{})

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if !errors.Is(err, ErrFolderBadLink) || !strings.Contains(err.Error(), "02.mp3") {
		t.Fatalf("want ErrFolderBadLink naming 02.mp3, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

// A linked folder is imported through its resolved path: the book and every
// row are stored under the real paths, never under the link.
func TestImportFolder_ALinkedFolderInsideTheAllowListIsStoredResolved(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Year One", chapterNames(3)...)
	alias := filepath.Join(e.root, "Year One (link)")
	link(t, dir, alias)
	e.tags(map[string]metadata.Metadata{})

	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: alias})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	rows, err := e.store.GetBookFiles(resp.ID)
	if err != nil || len(rows) != 3 {
		t.Fatalf("want 3 rows, got %d (%v)", len(rows), err)
	}
	realDir := e.real(dir)
	for _, r := range rows {
		if filepath.Dir(r.FilePath) != realDir {
			t.Errorf("row %q is not under the resolved folder %q", r.FilePath, realDir)
		}
	}
	book, err := e.store.GetBookByID(resp.ID)
	if err != nil || book == nil || book.FilePath != realDir {
		t.Errorf("book path = %v, want %q (%v)", book, realDir, err)
	}
}

// A linked sub-folder is searched like a sub-folder: audio behind it is nested
// audio, and nothing behind it is imported.
func TestImportFolder_ALinkedSubfolderWithAudioIsNestedAudio(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", "01.mp3", "02.mp3")
	_, shelf := e.folder("Shelf", "bonus.mp3")
	link(t, filepath.Dir(shelf[0]), filepath.Join(dir, "Bonus"))
	e.tags(map[string]metadata.Metadata{})

	if _, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir}); !errors.Is(err, ErrFolderNestedAudio) {
		t.Fatalf("want ErrFolderNestedAudio, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

// A link to nothing, named like audio, is refused like any audio link; a link
// that is not audio and not a folder is never read and does not matter,
// wherever it points.
func TestImportFolder_DanglingAudioLinksRefuseAndOtherLinksAreIgnored(t *testing.T) {
	t.Run("dangling audio link", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, _ := e.folder("Hush", "01.mp3")
		link(t, filepath.Join(e.root, "no-such-file"), filepath.Join(dir, "02.mp3"))
		e.tags(map[string]metadata.Metadata{})
		_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		if !errors.Is(err, ErrFolderBadLink) || !strings.Contains(err.Error(), "02.mp3") {
			t.Fatalf("want ErrFolderBadLink naming 02.mp3, got %v", err)
		}
	})
	t.Run("non-audio link out of the allow-list", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, _ := e.folder("Hush", "01.mp3", "02.mp3")
		_, outside := outsideFolder(t, "cover.jpg")
		link(t, outside[0], filepath.Join(dir, "cover.jpg"))
		e.tags(map[string]metadata.Metadata{})
		resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		if err != nil || resp.FileCount != 2 {
			t.Fatalf("want a 2-file import, got %+v, %v", resp, err)
		}
	})
}

// Two spellings of one folder are one folder: a second import through the other
// spelling is refused as already imported, whichever came first, and the book is
// keyed on the resolved path.
func TestImportFolder_ASymlinkAliasOfAnImportedFolderIsRefused(t *testing.T) {
	for _, aliasFirst := range []bool{false, true} {
		name := "real first"
		if aliasFirst {
			name = "alias first"
		}
		t.Run(name, func(t *testing.T) {
			e := newFolderEnv(t)
			dir, _ := e.folder("Year One", chapterNames(3)...)
			alias := filepath.Join(e.root, "Year One (link)")
			link(t, dir, alias)
			e.tags(map[string]metadata.Metadata{})
			first, second := dir, alias
			if aliasFirst {
				first, second = alias, dir
			}

			resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: first})
			if err != nil {
				t.Fatalf("first import: %v", err)
			}
			if resp.FolderPath != e.real(dir) {
				t.Errorf("the book is at %q, want the resolved folder %q", resp.FolderPath, e.real(dir))
			}
			if _, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: second}); !errors.Is(err, ErrFolderAlreadyImported) {
				t.Errorf("second import through the other spelling: want ErrFolderAlreadyImported, got %v", err)
			}
			if e.bookCount() != 1 {
				t.Errorf("want 1 book, got %d: the folder was imported twice", e.bookCount())
			}
		})
	}
}

// The per-folder lock is keyed on the resolved folder, so concurrent imports
// through different spellings still make one book.
func TestImportFolder_ConcurrentImportsThroughTwoSpellingsMakeOneBook(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Knightfall", chapterNames(6)...)
	alias := filepath.Join(e.root, "Knightfall (link)")
	link(t, dir, alias)
	e.tags(map[string]metadata.Metadata{})

	const callers = 8
	errs := make(chan error, callers)
	for i := range callers {
		go func() {
			p := dir
			if i%2 == 1 {
				p = alias
			}
			_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: p})
			errs <- err
		}()
	}
	ok := 0
	for range callers {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrFolderAlreadyImported):
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || e.bookCount() != 1 {
		t.Errorf("%d succeeded, %d books; want 1 and 1", ok, e.bookCount())
	}
}

// An allow-list entry that is itself a symlink still admits the real folders
// under it (on macOS /var is /private/var; a library root can be a link to a
// pool), and a folder reached through it is keyed on its real path.
func TestImportFolder_AllowListRootThroughASymlinkStillWorks(t *testing.T) {
	withSupportedExt(t)
	stubAudio(t, readableAudio)
	base := t.TempDir()
	realRoot := filepath.Join(base, "pool", "library")
	if err := os.MkdirAll(filepath.Join(realRoot, "Hush"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"01.mp3", "02.mp3"} {
		if err := os.WriteFile(filepath.Join(realRoot, "Hush", n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	linkRoot := filepath.Join(base, "library")
	link(t, realRoot, linkRoot)
	store := pebbleImportStore(t, linkRoot) // the allow-list names only the link
	scanner.SetStore(store)
	t.Cleanup(func() { scanner.SetStore(nil); metadata.SetMetadataExtractor(nil) })
	metadata.SetMetadataExtractor(tagExtractor(map[string]metadata.Metadata{}))
	svc := NewImportService(store)

	resp, err := svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: filepath.Join(linkRoot, "Hush")})
	if err != nil {
		t.Fatalf("ImportFolder through a linked root: %v", err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(realRoot, "Hush"))
	if resp.FolderPath != want || resp.FileCount != 2 {
		t.Errorf("got %q with %d files, want %q with 2", resp.FolderPath, resp.FileCount, want)
	}
}

// F1. Rows another writer stored under a link's spelling of the folder are found
// when the caller names the folder through that same link. The environment root
// has no links in it (newFolderEnv resolves the temp dir), so only the caller's
// spelling can find them: the cell fails if either lookup of the caller's
// spelling is removed, on a host where /var is not a link too.
func TestImportFolder_RowsStoredUnderTheCallersSpellingAreFound(t *testing.T) {
	setup := func(t *testing.T) (e *folderEnv, dir, alias string) {
		e = newFolderEnv(t)
		dir, _ = e.folder("Year One", "01.mp3", "02.mp3")
		alias = filepath.Join(e.root, "Year One (link)")
		link(t, dir, alias)
		e.tags(map[string]metadata.Metadata{})
		if got := e.real(e.root); got != e.root {
			t.Fatalf("the test root %q is not resolved (%q): the cell would pass for the wrong reason", e.root, got)
		}
		return e, dir, alias
	}
	t.Run("a book stored at the alias folder", func(t *testing.T) {
		e, _, alias := setup(t)
		other, err := e.store.CreateBook(&database.Book{Title: "Year One", FilePath: alias})
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: alias})
		var claimed *FolderAlreadyImportedError
		if !errors.As(err, &claimed) || len(claimed.Owners) != 1 || claimed.Owners[0].BookID != other.ID {
			t.Fatalf("want a 409 naming %s, got %v", other.ID, err)
		}
		if e.bookCount() != 1 {
			t.Errorf("want the 1 stored book, got %d", e.bookCount())
		}
	})
	t.Run("a row stored at alias/01.mp3", func(t *testing.T) {
		e, _, alias := setup(t)
		other, err := e.store.CreateBook(&database.Book{Title: "Year One", FilePath: filepath.Join(e.root, "Elsewhere")})
		if err != nil {
			t.Fatal(err)
		}
		row := filepath.Join(alias, "01.mp3")
		if err := e.store.CreateBookFile(&database.BookFile{BookID: other.ID, FilePath: row, TrackNumber: 1}); err != nil {
			t.Fatal(err)
		}
		_, err = e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: alias})
		var claimed *FolderAlreadyImportedError
		if !errors.As(err, &claimed) || len(claimed.Owners) != 1 || claimed.Owners[0].BookID != other.ID || claimed.Files != 1 {
			t.Fatalf("want a 409 naming %s for 1 file, got %v", other.ID, err)
		}
		if e.bookCount() != 1 {
			t.Errorf("want the 1 stored book, got %d", e.bookCount())
		}
	})
}

// F2. The same physical file under another spelling is a claim. A row stored
// through a link into the folder (HushLink/01.mp3) is not found by any path the
// import names when it is asked for the real folder, so the rows are found by
// content hash and kept when the path is the same file. A hard link is the same
// file too. A COPY with the same bytes is a different file: dedup's business, not
// an owner.
func TestImportFolder_TheSameFileUnderAnotherSpellingIsAClaim(t *testing.T) {
	hashed := func(t *testing.T, e *folderEnv, bookTitle, rowPath, content string) *database.Book {
		t.Helper()
		h, err := scanner.ComputeFileHash(content)
		if err != nil {
			t.Fatal(err)
		}
		b, err := e.store.CreateBook(&database.Book{Title: bookTitle, FilePath: filepath.Join(e.root, bookTitle)})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: rowPath, FileHash: h, TrackNumber: 1}); err != nil {
			t.Fatal(err)
		}
		return b
	}
	t.Run("a row under a link spelling", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, files := e.folder("Hush", "01.mp3", "02.mp3")
		alias := filepath.Join(e.root, "HushLink")
		link(t, dir, alias)
		e.tags(map[string]metadata.Metadata{})
		other := hashed(t, e, "Knightfall", filepath.Join(alias, "01.mp3"), files[0])

		_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		var claimed *FolderAlreadyImportedError
		if !errors.As(err, &claimed) || len(claimed.Owners) != 1 || claimed.Owners[0].BookID != other.ID {
			t.Fatalf("want a 409 naming %s, got %v", other.ID, err)
		}
		if e.bookCount() != 1 {
			t.Errorf("want only the stored book, got %d: the folder was imported twice", e.bookCount())
		}
	})
	t.Run("a row under a hard link", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, files := e.folder("Hush", "01.mp3", "02.mp3")
		_, shelf := e.folder("Shelf", "x.mp3")
		if err := os.Remove(shelf[0]); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(files[0], shelf[0]); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
		e.tags(map[string]metadata.Metadata{})
		other := hashed(t, e, "Knightfall", shelf[0], files[0])

		_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		var claimed *FolderAlreadyImportedError
		if !errors.As(err, &claimed) || claimed.Owners[0].BookID != other.ID {
			t.Fatalf("want a 409 naming %s, got %v", other.ID, err)
		}
	})
	t.Run("a copy with the same bytes is not a claim", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, _ := e.folder("Hush", "01.mp3", "02.mp3")
		_, copies := e.folder("Copy", "01.mp3")
		e.tags(map[string]metadata.Metadata{})
		hashed(t, e, "Knightfall", copies[0], copies[0])

		resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		if err != nil || resp.FileCount != 2 {
			t.Fatalf("want the 2-file import to go ahead beside a copy, got %+v, %v", resp, err)
		}
	})
	t.Run("a row whose file is gone is not a claim", func(t *testing.T) {
		e := newFolderEnv(t)
		dir, files := e.folder("Hush", "01.mp3", "02.mp3")
		e.tags(map[string]metadata.Metadata{})
		hashed(t, e, "Knightfall", filepath.Join(e.root, "Gone", "01.mp3"), files[0])

		if resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir}); err != nil || resp.FileCount != 2 {
			t.Fatalf("want the import to go ahead, got %+v, %v", resp, err)
		}
	})
}
