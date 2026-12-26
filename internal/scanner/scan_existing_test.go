// file: internal/scanner/scan_existing_test.go
// guid: f5390ae9-0910-4c20-811f-36ab977aec8e

package scanner

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// holdFixture is a pebble-backed scanner with one existing book imported
// under stored values, and helpers to count rows and read identity.
type holdFixture struct {
	t     *testing.T
	store *database.PebbleStore
	root  string
}

func newHoldFixture(t *testing.T) *holdFixture {
	t.Helper()
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	prevStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() {
		database.SetGlobalStore(prevStore)
		SetStore(nil)
	})
	prevConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prevConfig) })
	root := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	return &holdFixture{t: t, store: store, root: root}
}

func (f *holdFixture) write(rel, content string) string {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

type rowCounts struct{ books, authors, series, works int }

func (f *holdFixture) counts() rowCounts {
	f.t.Helper()
	b, err := f.store.GetAllBooksCore(0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	a, err := f.store.GetAllAuthors()
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := f.store.GetAllSeries()
	if err != nil {
		f.t.Fatal(err)
	}
	w, err := f.store.GetAllWorks()
	if err != nil {
		f.t.Fatal(err)
	}
	return rowCounts{len(b), len(a), len(s), len(w)}
}

type identity struct {
	title, author, series, narrator, work string
	position                              int
}

func (f *holdFixture) identityOf(b *database.Book) identity {
	f.t.Helper()
	id := identity{title: b.Title}
	if b.AuthorID != nil {
		if a, _ := f.store.GetAuthorByID(*b.AuthorID); a != nil {
			id.author = a.Name
		}
	}
	if b.SeriesID != nil {
		if s, _ := f.store.GetSeriesByID(*b.SeriesID); s != nil {
			id.series = s.Name
		}
	}
	if b.Narrator != nil {
		id.narrator = *b.Narrator
	}
	if b.WorkID != nil {
		id.work = *b.WorkID
	}
	if b.SeriesSequence != nil {
		id.position = *b.SeriesSequence
	}
	return id
}

func (f *holdFixture) byID(id string) *database.Book {
	f.t.Helper()
	b, err := f.store.GetBookByID(id)
	if err != nil || b == nil {
		f.t.Fatalf("GetBookByID(%s): %v", id, err)
	}
	return b
}

// importStored saves book as an earlier import (no folder-parse sources).
func (f *holdFixture) importStored(book *Book) *database.Book {
	f.t.Helper()
	if _, err := saveBookToDatabase(context.Background(), book); err != nil {
		f.t.Fatal(err)
	}
	b, err := f.store.GetBookByFilePath(book.FilePath)
	if err != nil || b == nil {
		f.t.Fatalf("stored import of %s: %v", book.FilePath, err)
	}
	return b
}

// reparsed is a scan of path whose every identity field the new folder
// parse reads differently from the stored row.
func reparsed(path string) *Book {
	return &Book{FilePath: path, Title: "Reparsed Title", Author: "Dorian Vex", Series: "Reparsed Series", Position: 5,
		Narrator: "Reparsed Narrator", Format: ".m4b", Duration: 100,
		folderParse: folderParsed{Title: "Reparsed Title", Author: "Dorian Vex", Series: "Reparsed Series",
			Narrator: "Reparsed Narrator"}}
}

var storedBook = identity{title: "Stored Title", author: "Mara Quill", series: "Stored Series",
	narrator: "Stored Narrator", position: 2}

func storedScan(path string) *Book {
	return &Book{FilePath: path, Title: "Stored Title", Author: "Mara Quill", Series: "Stored Series", Position: 2,
		Narrator: "Stored Narrator", Format: ".m4b", Duration: 100}
}

func sameIdentity(got, want identity) bool {
	got.work, want.work = "", ""
	return got == want
}

// A tagged move: the file carries the book's AUDIOBOOK_ORGANIZER_ID and sits
// at a new path. The relink repoints the row; the folder parse of the new
// path must not mint author, series or work rows first (the hold used to
// look at the path alone, find nothing, and resolve the new parse's values
// before the relink returned).
func TestSaveBookToDatabase_MovedBookHoldsAgainstOrganizerIDRow(t *testing.T) {
	f := newHoldFixture(t)
	old := f.write("old/book.m4b", "moved book bytes")
	stored := f.importStored(storedScan(old))
	want := f.identityOf(stored)
	before := f.counts()

	moved := f.write("new place/book.m4b", "moved book bytes")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	scan := reparsed(moved)
	scan.BookOrganizerID = stored.ID
	if _, err := saveBookToDatabase(context.Background(), scan); err != nil {
		t.Fatal(err)
	}
	if after := f.counts(); after != before {
		t.Fatalf("a moved book created rows: %+v -> %+v", before, after)
	}
	got := f.byID(stored.ID)
	if got.FilePath != moved {
		t.Fatalf("relink: path %q, want %q", got.FilePath, moved)
	}
	if id := f.identityOf(got); id != want {
		t.Fatalf("moved book rewritten: %+v, want %+v", id, want)
	}
}

// An untagged rename: same content, new path, no organizer-ID tag. The hash
// lookup finds the stored row and the scan version-links a new row to it
// (main's untagged-move handling, unchanged here). The new row takes the
// stored identity, the stored row is not rewritten, and no author, series or
// work row comes from the new parse.
func TestSaveBookToDatabase_RenamedBookHoldsAgainstHashMatch(t *testing.T) {
	f := newHoldFixture(t)
	old := f.write("book/Stored Title.m4b", "renamed book bytes")
	stored := f.importStored(storedScan(old))
	want := f.identityOf(stored)
	before := f.counts()

	renamed := f.write("book/Reparsed Title.m4b", "renamed book bytes")
	if err := os.Remove(old); err != nil { // a rename, not a second copy
		t.Fatal(err)
	}
	if _, err := saveBookToDatabase(context.Background(), reparsed(renamed)); err != nil {
		t.Fatal(err)
	}
	after := f.counts()
	if after.authors != before.authors || after.series != before.series || after.works != before.works {
		t.Fatalf("a renamed book created author/series/work rows: %+v -> %+v", before, after)
	}
	if id := f.identityOf(f.byID(stored.ID)); !sameIdentity(id, want) || id.work != want.work {
		t.Fatalf("stored row rewritten: %+v, want %+v", id, want)
	}
	nb, err := f.store.GetBookByFilePath(renamed)
	if err != nil {
		t.Fatal(err)
	}
	if nb != nil {
		if id := f.identityOf(nb); !sameIdentity(id, storedBook) || id.work != want.work {
			t.Fatalf("the renamed copy took the new parse: %+v, want the stored identity %+v", id, want)
		}
	}
}

// A multi-file book whose first file changed (a re-sorted chapter order:
// the group's path is only its first file). The ownership check sees
// one live book owning every scanned file, all of its files among them --
// the same book. The rescan merges into it: no new book (the segment vote
// used to match the book to itself and mint a second row over the same
// files), no author, series or work row, nothing rewritten.
func TestSaveBookToDatabase_MultiFileOrderChangeIsTheSameBook(t *testing.T) {
	f := newHoldFixture(t)
	a := f.write("multi/01.mp3", "chapter one bytes")
	b := f.write("multi/02.mp3", "chapter two bytes")
	c := f.write("multi/03.mp3", "chapter three bytes")
	first := storedScan(a)
	first.Format = ".mp3"
	first.SegmentFiles = []string{a, b, c}
	stored := f.importStored(first)
	want := f.identityOf(stored)
	var rows []*database.BookFile
	for i, p := range []string{a, b, c} {
		h, err := ComputeFileHash(p)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, &database.BookFile{BookID: stored.ID, FilePath: p, FileHash: h, TrackNumber: i + 1})
	}
	if err := f.store.BatchCreateBookFiles(rows); err != nil {
		t.Fatal(err)
	}
	before := f.counts()

	scan := reparsed(b)
	scan.Format = ".mp3"
	scan.SegmentFiles = []string{b, a, c}
	if _, err := saveBookToDatabase(context.Background(), scan); err != nil {
		t.Fatal(err)
	}
	if after := f.counts(); after != before {
		t.Fatalf("a multi-file order change created rows: %+v -> %+v", before, after)
	}
	if id := f.identityOf(f.byID(stored.ID)); id != want {
		t.Fatalf("multi-file book rewritten: %+v, want %+v", id, want)
	}
}

// A held title (folder-derived) holds the work and the series position the
// scan derived from it; a USER title lock holds the work, and holds the
// position only when it was read off the title -- a tag's series index still
// lands.
func TestApplyScannerFields_TitleLockHoldsWorkAndTitlePosition(t *testing.T) {
	work, other := "work-stored", "work-scanned"
	seq, scannedSeq := 2, 7
	dst := &database.Book{Title: "Stored", WorkID: &work, SeriesSequence: &seq}
	scanned := &database.Book{Title: "Scanned", WorkID: &other, SeriesSequence: &scannedSeq}
	book := &Book{Title: "Scanned", folderParse: folderParsed{Title: "Scanned"}}
	applyScannerFields(dst, scanned, folderDerivedLocks(nil, book))
	if dst.Title != "Stored" || *dst.WorkID != work || *dst.SeriesSequence != seq {
		t.Fatalf("held title leaked: title=%q work=%q seq=%d", dst.Title, *dst.WorkID, *dst.SeriesSequence)
	}
	applyScannerFields(dst, scanned, map[string]bool{database.FieldKeyAuthorName: true})
	if *dst.WorkID != work {
		t.Fatalf("an author lock must hold the work too, got %q", *dst.WorkID)
	}
	userTitleLock := map[string]bool{database.FieldKeyTitle: true}
	fromTitle := &Book{Title: "Scanned 7", positionFromTitle: true}
	dst = &database.Book{Title: "Stored", WorkID: &work, SeriesSequence: &seq}
	applyScannerFields(dst, scanned, folderDerivedLocks(userTitleLock, fromTitle))
	if *dst.WorkID != work || *dst.SeriesSequence != seq {
		t.Fatalf("user title lock: work=%q seq=%d, want both held", *dst.WorkID, *dst.SeriesSequence)
	}
	fromTag := &Book{Title: "Scanned"}
	applyScannerFields(dst, scanned, folderDerivedLocks(userTitleLock, fromTag))
	if *dst.WorkID != work || *dst.SeriesSequence != scannedSeq {
		t.Fatalf("user title lock, tag position: work=%q seq=%d, want work held and the tag position", *dst.WorkID, *dst.SeriesSequence)
	}
	applyScannerFields(dst, scanned, nil)
	if *dst.WorkID != other || *dst.SeriesSequence != scannedSeq {
		t.Fatalf("unlocked: work=%q seq=%d, want the scanned values", *dst.WorkID, *dst.SeriesSequence)
	}
}

// seriesFromTitle marks the positions it reads off the title.
func TestSeriesFromTitle_MarksTitlePositions(t *testing.T) {
	b := &Book{Title: "The Way of Kings Book 3", FilePath: "/srv/x/01.m4b"}
	seriesFromTitle(b)
	if b.Position != 3 || !b.positionFromTitle {
		t.Fatalf("title position: %d fromTitle=%v", b.Position, b.positionFromTitle)
	}
	tagged := &Book{Title: "The Way of Kings Book 3", Position: 1, FilePath: "/srv/x/01.m4b"}
	seriesFromTitle(tagged)
	if tagged.Position != 1 || tagged.positionFromTitle {
		t.Fatalf("tag position must stand: %d fromTitle=%v", tagged.Position, tagged.positionFromTitle)
	}
}

// A track number read in front of a title is dropped with the folder parse's
// copy, and gives no series position.
func TestDropTitlePrefix(t *testing.T) {
	b := &Book{Title: "03 - Quillmoor", FilePath: "/srv/x"}
	b.folderParse.Title = "03 - Quillmoor"
	dropTitlePrefix(b, "")
	if b.Title != "Quillmoor" || b.folderParse.Title != "Quillmoor" || b.Position != 0 {
		t.Fatalf("title %q, folder title %q, position %d", b.Title, b.folderParse.Title, b.Position)
	}
	piece := &Book{Title: "03 - Quillmoor", Duration: 600}
	dropTitlePrefix(piece, "/srv/x/03 - Quillmoor.mp3")
	if piece.Title != "03 - Quillmoor" {
		t.Fatalf("a chapter file lost its number: %q", piece.Title)
	}
}

// A rescan neither puts a track number back in front of a title nor removes
// one; a different title still lands.
func TestApplyScannerFields_TitlePrefixIsNoNews(t *testing.T) {
	work := "scanned-work"
	for _, c := range []struct{ stored, scanned, want string }{
		{"Quillmoor", "03 - Quillmoor", "Quillmoor"},
		{"03 - Quillmoor", "Quillmoor", "03 - Quillmoor"},
		{"03 - Quillmoor", "Brackenfall", "Brackenfall"},
	} {
		dst := &database.Book{Title: c.stored}
		applyScannerFields(dst, &database.Book{Title: c.scanned, WorkID: &work}, nil)
		if dst.Title != c.want {
			t.Errorf("stored %q, scanned %q: got %q, want %q", c.stored, c.scanned, dst.Title, c.want)
		}
		if held := c.want == c.stored; held != (dst.WorkID == nil) {
			t.Errorf("stored %q, scanned %q: work %v, title held %v", c.stored, c.scanned, dst.WorkID, held)
		}
	}
}
