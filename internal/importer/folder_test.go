// file: internal/importer/folder_test.go
// version: 1.0.0
// guid: ac01c392-af32-44c9-8ff7-b82f3f33fc7c
// last-edited: 2026-11-29

package importer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// Fixtures follow the repo rule: titles are Batman comic titles and storylines
// only, people are Batman characters.

// chapterTitles are 14 different per-chapter title tags. A real rip tags every
// chapter file with its own title, which is exactly what made the folder scan
// split a folder into several books.
var chapterTitles = []string{
	"Hush", "The Long Halloween", "Knightfall", "The Court of Owls", "A Death in the Family",
	"The Killing Joke", "Dark Victory", "No Man's Land", "Under the Red Hood", "Zero Year",
	"Death of the Family", "Endgame", "Batman and Son", "Arkham Asylum",
}

// tagExtractor serves a fixed tag reading per file base name; a name with no
// entry is an unreadable file.
type tagExtractor map[string]metadata.Metadata

func (e tagExtractor) ExtractMetadata(filePath string) (metadata.Metadata, error) {
	m, ok := e[filepath.Base(filePath)]
	if !ok {
		return metadata.Metadata{}, errors.New("unreadable")
	}
	return m, nil
}

// chapterTag is one chapter's tag reading. track 0 means no track tag.
func chapterTag(title string, track, total int) metadata.Metadata {
	m := metadata.Metadata{
		Title:  title,
		Artist: "Alfred Pennyworth",
		Album:  "Year One",
	}
	if track > 0 {
		m.TrackNumber, m.TrackTotal = track, total
		m.AllTags = map[string]string{"TRCK": fmt.Sprintf("%d/%d", track, total)}
	}
	return m
}

// folderEnv is a real store, the allowed library root, and the scanner wired to
// the same store, as the server wires them.
type folderEnv struct {
	t     *testing.T
	root  string
	store *database.PebbleStore
	svc   *ImportService
}

func newFolderEnv(t *testing.T) *folderEnv {
	t.Helper()
	withSupportedExt(t)
	root := filepath.Join(t.TempDir(), "downloads")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	store := pebbleImportStore(t, root)
	scanner.SetStore(store)
	t.Cleanup(func() { scanner.SetStore(nil); metadata.SetMetadataExtractor(nil) })
	return &folderEnv{t: t, root: root, store: store, svc: NewImportService(store)}
}

// folder writes names into root/sub (creating it) and returns the folder and
// the absolute path of each name.
func (e *folderEnv) folder(sub string, names ...string) (string, []string) {
	e.t.Helper()
	dir := filepath.Join(e.root, sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	paths := make([]string, len(names))
	for i, n := range names {
		paths[i] = filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(paths[i]), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(paths[i], []byte("audio "+n), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	return dir, paths
}

func (e *folderEnv) tags(m map[string]metadata.Metadata) {
	metadata.SetMetadataExtractor(tagExtractor(m))
}

// liveBooks counts the books the store holds.
func (e *folderEnv) bookCount() int {
	e.t.Helper()
	books, err := e.store.GetAllBooksCore(0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(books)
}

func chapterNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("ch%02d.mp3", i+1)
	}
	return names
}

// THE REGRESSION. A 14-file folder whose files each carry their own title tag
// must become ONE book with 14 book_file rows in track order. The folder scan
// turned this shape into 3 books and left files orphaned.
//
// The track tags run backwards against the file names (ch14 is track 1), so a
// row order that came from the file names, or from a per-file grouping, fails
// here as well as one that came from the title tags.
func TestImportFolder_FourteenChaptersWithOwnTitleTagsIsOneBook(t *testing.T) {
	e := newFolderEnv(t)
	names := chapterNames(14)
	dir, _ := e.folder("Year One", names...)
	tags := map[string]metadata.Metadata{}
	for i, n := range names {
		tags[n] = chapterTag(chapterTitles[i], 14-i, 14)
	}
	e.tags(tags)

	resp, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}

	if got := e.bookCount(); got != 1 {
		t.Fatalf("want exactly 1 book, got %d: the folder was split", got)
	}
	if slices.Contains(chapterTitles, resp.Title) {
		t.Errorf("book title %q is one chapter's title tag; the folder-aware assembly must decide it", resp.Title)
	}
	if resp.Title != "Year One" {
		t.Errorf("book title = %q, want the folder's %q", resp.Title, "Year One")
	}
	book, err := e.store.GetBookByID(resp.ID)
	if err != nil || book == nil {
		t.Fatalf("GetBookByID: %v %v", book, err)
	}
	if book.FilePath != dir {
		t.Errorf("book FilePath = %q, want the folder %q", book.FilePath, dir)
	}

	rows, err := e.store.GetBookFiles(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 14 || resp.FileCount != 14 || len(resp.Files) != 14 {
		t.Fatalf("want 14 book_files, store has %d, response says %d / %d", len(rows), resp.FileCount, len(resp.Files))
	}
	for i, f := range resp.Files {
		wantName := fmt.Sprintf("ch%02d.mp3", 14-i) // track i+1 is file ch(14-i)
		if f.FileName != wantName || f.TrackNumber != i+1 {
			t.Errorf("position %d: got %s track %d, want %s track %d", i, f.FileName, f.TrackNumber, wantName, i+1)
		}
	}
	for _, r := range rows {
		if r.BookID != resp.ID {
			t.Errorf("row %s belongs to %s, want %s", r.FilePath, r.BookID, resp.ID)
		}
		if r.FileHash == "" {
			t.Errorf("row %s has no content hash", filepath.Base(r.FilePath))
		}
	}
}

// Track tags that cannot be trusted for the whole book (one file has none) are
// not used for ANY file: the rows fall back to natural filename order, in which
// "Chapter 2" precedes "Chapter 10".
func TestImportFolder_PartialTrackTagsFallBackToNaturalFilenameOrder(t *testing.T) {
	e := newFolderEnv(t)
	names := []string{"Chapter 10.mp3", "Chapter 2.mp3", "Chapter 1.mp3", "Chapter 11.mp3"}
	dir, _ := e.folder("Dark Victory", names...)
	e.tags(map[string]metadata.Metadata{
		"Chapter 10.mp3": chapterTag("Hush", 4, 4),
		"Chapter 2.mp3":  chapterTag("Knightfall", 3, 4),
		"Chapter 1.mp3":  chapterTag("Zero Year", 0, 0), // no track tag: the book's tags are refused
		"Chapter 11.mp3": chapterTag("Endgame", 1, 4),
	})

	resp, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	want := []string{"Chapter 1.mp3", "Chapter 2.mp3", "Chapter 10.mp3", "Chapter 11.mp3"}
	var got []string
	for i, f := range resp.Files {
		got = append(got, f.FileName)
		if f.TrackNumber != i+1 {
			t.Errorf("%s: track %d, want positional %d", f.FileName, f.TrackNumber, i+1)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want natural filename order %v", got, want)
	}
}

// Untagged, track-less files: natural order again, and the title is the folder.
func TestImportFolder_UnreadableTagsStillImportInNaturalOrder(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Batman Year One", "Part 3.mp3", "Part 1.mp3", "Part 20.mp3", "Part 2.mp3")
	e.tags(map[string]metadata.Metadata{}) // every read fails

	resp, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	var got []string
	for _, f := range resp.Files {
		got = append(got, f.FileName)
	}
	if want := []string{"Part 1.mp3", "Part 2.mp3", "Part 3.mp3", "Part 20.mp3"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if e.bookCount() != 1 {
		t.Errorf("want 1 book, got %d", e.bookCount())
	}
}

func TestImportFolder_RefusesOutsideAllowedDirectories(t *testing.T) {
	e := newFolderEnv(t)
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "01.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: outside})
	if !errors.Is(err, fileops.ErrPathNotAllowed) {
		t.Fatalf("want ErrPathNotAllowed, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

func TestImportFolder_RefusesEmptyAndNonAudioFolders(t *testing.T) {
	e := newFolderEnv(t)
	empty, _ := e.folder("Empty Cowl")
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: empty}); !errors.Is(err, ErrFolderNoAudio) {
		t.Errorf("empty folder: want ErrFolderNoAudio, got %v", err)
	}
	// Cover art, a cue sheet and a Mac resource-fork stub are not chapters.
	junk, _ := e.folder("Junk Only", "cover.jpg", "book.cue", "._01.mp3")
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: junk}); !errors.Is(err, ErrFolderNoAudio) {
		t.Errorf("non-audio folder: want ErrFolderNoAudio, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("refused imports created %d book(s)", e.bookCount())
	}
}

func TestImportFolder_RefusesAFileAndAMissingPath(t *testing.T) {
	e := newFolderEnv(t)
	_, paths := e.folder("Bat Signal", "01.mp3")
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: paths[0]}); !errors.Is(err, ErrFolderNotDirectory) {
		t.Errorf("a file: want ErrFolderNotDirectory, got %v", err)
	}
	_, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: filepath.Join(e.root, "Never Existed")})
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing folder: want os.ErrNotExist, got %v", err)
	}
}

// Audio in a sub-folder refuses the whole import: the folder is a shelf (or a
// multi-disc layout), and one book must not swallow the others. The refusal
// holds whether or not the named folder has audio of its own, and at any depth.
func TestImportFolder_RefusesAudioInSubfolders(t *testing.T) {
	cases := []struct {
		name  string
		files []string
	}{
		{"shelf of books, none directly in the folder", []string{"Hush/01.mp3", "Knightfall/01.mp3"}},
		{"audio in the folder and in a sub-folder", []string{"01.mp3", "02.mp3", "Bonus/01.mp3"}},
		{"audio three levels down", []string{"01.mp3", "CD1/Part/Deep/01.m4b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newFolderEnv(t)
			dir, _ := e.folder("Shelf", tc.files...)
			_, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
			if !errors.Is(err, ErrFolderNestedAudio) {
				t.Fatalf("want ErrFolderNestedAudio, got %v", err)
			}
			if e.bookCount() != 0 {
				t.Errorf("a refused import created %d book(s)", e.bookCount())
			}
		})
	}
}

// ...but a sub-folder with no audio in it (art, scans) is not a reason to refuse,
// and naming the leaf of a shelf imports just that book.
func TestImportFolder_AllowsAudiolessSubfoldersAndNamedLeaf(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Shelf", "Hush/01.mp3", "Hush/02.mp3", "Knightfall/01.mp3", "Art/front.jpg")
	e.tags(map[string]metadata.Metadata{})

	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir}); !errors.Is(err, ErrFolderNestedAudio) {
		t.Fatalf("the shelf: want ErrFolderNestedAudio, got %v", err)
	}
	resp, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: filepath.Join(dir, "Hush")})
	if err != nil {
		t.Fatalf("the leaf: %v", err)
	}
	if resp.FileCount != 2 || e.bookCount() != 1 {
		t.Errorf("leaf import: %d files, %d books, want 2 and 1", resp.FileCount, e.bookCount())
	}

	art, _ := e.folder("Book With Art", "01.mp3", "scans/page1.jpg")
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: art}); err != nil {
		t.Errorf("a sub-folder with no audio must not refuse: %v", err)
	}
}

func TestImportFolder_RefusesMoreFilesThanOneBookMayHold(t *testing.T) {
	e := newFolderEnv(t)
	names := make([]string, scanner.MaxFolderBookFiles+1)
	for i := range names {
		names[i] = fmt.Sprintf("%04d.mp3", i)
	}
	dir, _ := e.folder("Whole Shelf", names...)
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir}); !errors.Is(err, ErrFolderTooManyFiles) {
		t.Fatalf("want ErrFolderTooManyFiles, got %v", err)
	}
	if e.bookCount() != 0 {
		t.Errorf("a refused import created %d book(s)", e.bookCount())
	}
}

// A file that already belongs to a book refuses the import and creates nothing,
// whatever state the owner is in: the row writer keeps a stored row's BookID,
// so a soft-deleted or missing owner would keep the file and the new book would
// come out short.
func TestImportFolder_RefusesFilesAlreadyInTheLibrary(t *testing.T) {
	type setup func(t *testing.T, e *folderEnv, file string) (ownerID, wantState string)
	owner := func(t *testing.T, e *folderEnv, file string, mark func(*database.Book)) string {
		t.Helper()
		b := &database.Book{Title: "Hush", FilePath: file}
		mark(b)
		created, err := e.store.CreateBook(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.CreateBookFile(&database.BookFile{BookID: created.ID, FilePath: file, TrackNumber: 1}); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	cases := map[string]setup{
		"live": func(t *testing.T, e *folderEnv, f string) (string, string) {
			return owner(t, e, f, func(*database.Book) {}), "live"
		},
		"soft_deleted": func(t *testing.T, e *folderEnv, f string) (string, string) {
			yes := true
			return owner(t, e, f, func(b *database.Book) { b.MarkedForDeletion = &yes }), "soft_deleted"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newFolderEnv(t)
			dir, paths := e.folder("Court of Owls", "01.mp3", "02.mp3", "03.mp3")
			e.tags(map[string]metadata.Metadata{})
			ownerID, state := setup(t, e, paths[1])
			before := e.bookCount()

			_, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
			if !errors.Is(err, ErrFolderAlreadyImported) {
				t.Fatalf("want ErrFolderAlreadyImported, got %v", err)
			}
			var claimed *FolderAlreadyImportedError
			if !errors.As(err, &claimed) || len(claimed.Owners) != 1 ||
				claimed.Owners[0].BookID != ownerID || claimed.Owners[0].State != state || claimed.Files != 1 {
				t.Errorf("error = %+v, want one %s owner %s holding 1 file", claimed, state, ownerID)
			}
			if got := e.bookCount(); got != before {
				t.Errorf("a refused import created %d book(s)", got-before)
			}
		})
	}
}

// A second import of the same folder is refused (the first one's rows), and a
// book stored at the folder with no rows yet is refused too.
func TestImportFolder_SecondImportAndBookAtFolderAreRefused(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Zero Year", chapterNames(3)...)
	e.tags(map[string]metadata.Metadata{})
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir}); !errors.Is(err, ErrFolderAlreadyImported) {
		t.Errorf("second import: want ErrFolderAlreadyImported, got %v", err)
	}
	if e.bookCount() != 1 {
		t.Errorf("want 1 book after a refused repeat, got %d", e.bookCount())
	}

	other, _ := e.folder("Endgame", chapterNames(2)...)
	if _, err := e.store.CreateBook(&database.Book{Title: "Endgame", FilePath: other}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: other}); !errors.Is(err, ErrFolderAlreadyImported) {
		t.Errorf("book at folder: want ErrFolderAlreadyImported, got %v", err)
	}
}

// Hidden files are not chapters: a "._" stub beside the real files is neither
// imported nor counted.
func TestImportFolder_IgnoresHiddenAudioNamedFiles(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Batman and Son", "01.mp3", "02.mp3", "._01.mp3", "._02.mp3")
	e.tags(map[string]metadata.Metadata{})
	resp, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FileCount != 2 {
		t.Errorf("want 2 files, got %d (%v)", resp.FileCount, resp.Files)
	}
	for _, f := range resp.Files {
		if strings.HasPrefix(f.FileName, ".") {
			t.Errorf("hidden file %s was imported", f.FileName)
		}
	}
}

// The import never moves or rewrites a file and never organizes: the folder and
// every file are exactly where and what they were.
func TestImportFolder_LeavesTheFilesAlone(t *testing.T) {
	e := newFolderEnv(t)
	dir, paths := e.folder("Under the Red Hood", chapterNames(3)...)
	e.tags(map[string]metadata.Metadata{})
	before := make([]string, len(paths))
	for i, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[i] = string(b)
	}
	if _, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir}); err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil || string(b) != before[i] {
			t.Errorf("%s changed or moved (err %v)", filepath.Base(p), err)
		}
	}
}

// Concurrent imports of the same folder make one book: the duplicate check and
// the row creation are one critical section per folder.
func TestImportFolder_ConcurrentImportsOfOneFolderMakeOneBook(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Knightfall", chapterNames(6)...)
	e.tags(map[string]metadata.Metadata{})

	const callers = 8
	errs := make(chan error, callers)
	for range callers {
		go func() {
			_, err := e.svc.ImportFolder(&ImportFolderRequest{FolderPath: dir})
			errs <- err
		}()
	}
	ok, refused := 0, 0
	for range callers {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrFolderAlreadyImported):
			refused++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || refused != callers-1 || e.bookCount() != 1 {
		t.Errorf("%d succeeded, %d refused, %d books; want 1, %d, 1", ok, refused, e.bookCount(), callers-1)
	}
}
