// file: internal/plugins/dedup/quarantine_whole_book_guard_test.go
// guid: 9cbd890c-2ce0-4472-94f9-7d32ee07a846

package dedup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Ten books called "Chapter 01" are ten different books' first chapters, or ten
// short books with a lost title. Only a title that is known to be a publisher's
// ident or credits says the file is no book.
func TestQuarantineChapterArtifacts_SharedTitleAloneIsNotAnArtifact(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	p := &Plugin{store: pebble}
	var ids []string
	for i := range 12 {
		ids = append(ids, mkBook(t, pebble, "Chapter 01", i, 600))
	}
	if err := runQuarantine(t, p, true); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if isMarkedDeleted(t, pebble, id) {
			t.Fatalf("%s was trashed for sharing the title %q", id, "Chapter 01")
		}
	}
}

// A never-probed file big enough to run past the duration limit may be a whole
// book, whatever its title collides with.
func TestQuarantineChapterArtifacts_BigUnscannedFileIsHeld(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	p := &Plugin{store: pebble}
	small := make([]string, 0, 10)
	for i := range 10 {
		small = append(small, mkBook(t, pebble, "Introduction", i, 0))
	}
	path := "/audio/big.m4b"
	big, err := pebble.CreateBook(&database.Book{Title: "Introduction", FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := pebble.CreateBookFile(&database.BookFile{BookID: big.ID, FilePath: path, FileSize: 300 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := runQuarantine(t, p, true); err != nil {
		t.Fatal(err)
	}
	if isMarkedDeleted(t, pebble, big.ID) {
		t.Fatal("a 300 MB file of unknown length was trashed as a chapter artifact")
	}
	if !isMarkedDeleted(t, pebble, small[0]) {
		t.Fatal("control: a small ident must still go")
	}
}

// The book's one file record names an old path; its audio is on disk at its own
// path, on no record. Trashing it would lose the audio.
func TestQuarantineChapterArtifacts_UnrecordedAudioIsHeld(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	p := &Plugin{store: pebble}
	dir := t.TempDir()
	for i := range 10 {
		mkBook(t, pebble, "Introduction", i, 30)
	}
	path := filepath.Join(dir, "real.m4b")
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := pebble.CreateBook(&database.Book{Title: "Introduction", FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := pebble.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: filepath.Join(dir, "old.m4b"), Duration: database.Secs(30), FileSize: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := runQuarantine(t, p, true); err != nil {
		t.Fatal(fmt.Errorf("run: %w", err))
	}
	if isMarkedDeleted(t, pebble, b.ID) {
		t.Fatal("a book whose audio no record names was trashed")
	}
}
