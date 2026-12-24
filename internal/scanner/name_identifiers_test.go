// file: internal/scanner/name_identifiers_test.go
// guid: 0f6b2d84-5c1e-4a97-8e3b-7d9a2c6e1f45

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

// An ASIN or ISBN in a file or folder name is stored as Book.NameIdentifiers,
// evidence for the search, and never as the book's ASIN/ISBN: not on a new
// row, not over a tag's ASIN, not over one a person set.
func TestSaveBookToDatabase_NameIdentifiersNeverFillCanonicalFields(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	prevStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() {
		database.SetGlobalStore(prevStore)
		SetStore(nil)
	})
	prevConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prevConfig) })
	rootDir := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(rootDir) })

	write := func(dir, name string) string {
		t.Helper()
		d := filepath.Join(rootDir, dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte("content of "+dir+name), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	read := func(path string) *database.Book {
		t.Helper()
		b, err := store.GetBookByFilePath(path)
		if err != nil || b == nil {
			t.Fatalf("GetBookByFilePath(%s): %v", path, err)
		}
		return b
	}
	save := func(b *Book) {
		t.Helper()
		if _, err := saveBookToDatabase(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("new row: evidence only", func(t *testing.T) {
		p := write("Batman Year One [B0GOTHAM99]", "Batman Year One 9780000000019.m4b")
		save(&Book{FilePath: p, Title: "Batman Year One", Author: "Bruce Wayne", Format: ".m4b", Duration: 100})
		b := read(p)
		if b.ASIN != nil || b.ISBN13 != nil || b.ISBN10 != nil {
			t.Fatalf("a name identifier filled a canonical field: asin=%v isbn13=%v isbn10=%v", b.ASIN, b.ISBN13, b.ISBN10)
		}
		want := database.NameIdentifiers{ASIN: "B0GOTHAM99", ASINSource: "folder_name", ISBN13: "9780000000019", ISBNSource: "file_name"}
		if b.NameIdentifiers == nil || *b.NameIdentifiers != want {
			t.Fatalf("NameIdentifiers = %+v, want %+v", b.NameIdentifiers, want)
		}
	})

	t.Run("tag ASIN is kept, name ASIN is evidence", func(t *testing.T) {
		p := write("Hush B0GOTHAM99", "Hush.m4b")
		save(&Book{FilePath: p, Title: "Hush", Author: "Selina Kyle", ASIN: "B0WAYNE001", Format: ".m4b", Duration: 100})
		b := read(p)
		if b.ASIN == nil || *b.ASIN != "B0WAYNE001" {
			t.Fatalf("ASIN = %v, want the tag's B0WAYNE001", b.ASIN)
		}
		if b.NameIdentifiers == nil || b.NameIdentifiers.ASIN != "B0GOTHAM99" {
			t.Fatalf("NameIdentifiers = %+v", b.NameIdentifiers)
		}
	})

	t.Run("rescan never overwrites a person-set ASIN or ISBN", func(t *testing.T) {
		p := write("The Long Halloween B0ARKHAM11", "The Long Halloween ISBN 1930000022.m4b")
		save(&Book{FilePath: p, Title: "The Long Halloween", Author: "Harvey Dent", Format: ".m4b", Duration: 100})
		b := read(p)
		asin, isbn := "B0PERSON01", "9791000000022"
		b.ASIN, b.ISBN13 = &asin, &isbn
		if _, err := store.UpdateBook(b.ID, b); err != nil {
			t.Fatal(err)
		}
		save(&Book{FilePath: p, Title: "The Long Halloween", Author: "Harvey Dent", Format: ".m4b", Duration: 100})
		got := read(p)
		if got.ASIN == nil || *got.ASIN != asin || got.ISBN13 == nil || *got.ISBN13 != isbn {
			t.Fatalf("rescan overwrote a set identifier: asin=%v isbn13=%v", got.ASIN, got.ISBN13)
		}
		if got.NameIdentifiers == nil || got.NameIdentifiers.ASIN != "B0ARKHAM11" || got.NameIdentifiers.ISBN13 != "9781930000025" {
			t.Fatalf("NameIdentifiers = %+v", got.NameIdentifiers)
		}
	})

	t.Run("a ripper's ASIN tag is evidence and replaces no ASIN", func(t *testing.T) {
		p := write("Dark Victory", "Dark Victory.m4b")
		scanned := func() *Book {
			return &Book{FilePath: p, Title: "Dark Victory", Author: "Harvey Dent", FileTagASIN: "B0RIPPER01", Format: ".m4b", Duration: 100}
		}
		save(scanned())
		b := read(p)
		want := database.NameIdentifiers{ASIN: "B0RIPPER01", ASINSource: "file_tag"}
		if b.ASIN != nil || b.NameIdentifiers == nil || *b.NameIdentifiers != want {
			t.Fatalf("asin=%v NameIdentifiers=%+v, want none and %+v", b.ASIN, b.NameIdentifiers, want)
		}
		asin := "B0PERSON01"
		b.ASIN = &asin
		if _, err := store.UpdateBook(b.ID, b); err != nil {
			t.Fatal(err)
		}
		save(scanned())
		if got := read(p); got.ASIN == nil || *got.ASIN != asin {
			t.Fatalf("rescan replaced the ASIN: %v", got.ASIN)
		}
	})

	t.Run("a tag and a name that disagree name no ASIN", func(t *testing.T) {
		p := write("Catwoman B0GOTHAM99", "Catwoman 9780000000019.m4b")
		save(&Book{FilePath: p, Title: "Catwoman", Author: "Selina Kyle", FileTagASIN: "B0RIPPER01", Format: ".m4b", Duration: 100})
		want := database.NameIdentifiers{ISBN13: "9780000000019", ISBNSource: "file_name"}
		if b := read(p); b.NameIdentifiers == nil || *b.NameIdentifiers != want {
			t.Fatalf("NameIdentifiers = %+v, want %+v", b.NameIdentifiers, want)
		}
	})

	t.Run("no identifier in the names stores none", func(t *testing.T) {
		p := write("Batman Year One (1986)", "Batman Year One.m4b")
		save(&Book{FilePath: p, Title: "Batman Year One", Author: "Bruce Wayne", Format: ".m4b", Duration: 100})
		if b := read(p); b.NameIdentifiers != nil || b.ASIN != nil {
			t.Fatalf("got NameIdentifiers=%+v ASIN=%v, want none", b.NameIdentifiers, b.ASIN)
		}
	})
}

// The overlay keeps the canonical fields and an earlier scan's evidence when
// this scan read none.
func TestApplyScannerFields_NameIdentifiers(t *testing.T) {
	asin := "B0WAYNE001"
	prior := &database.NameIdentifiers{ASIN: "B0GOTHAM99", ASINSource: "folder_name"}

	dst := &database.Book{ASIN: &asin, NameIdentifiers: prior}
	applyScannerFields(dst, &database.Book{}, nil)
	if dst.NameIdentifiers != prior {
		t.Fatalf("a scan that read no identifier dropped the earlier one: %+v", dst.NameIdentifiers)
	}

	fresh := &database.NameIdentifiers{ASIN: "B0ARKHAM11", ASINSource: "file_name"}
	empty := &database.Book{}
	applyScannerFields(empty, &database.Book{NameIdentifiers: fresh}, nil)
	if empty.ASIN != nil || empty.ISBN13 != nil || empty.NameIdentifiers != fresh {
		t.Fatalf("overlay: asin=%v isbn13=%v name=%+v", empty.ASIN, empty.ISBN13, empty.NameIdentifiers)
	}
	applyScannerFields(dst, &database.Book{NameIdentifiers: fresh}, nil)
	if dst.ASIN == nil || *dst.ASIN != "B0WAYNE001" || dst.NameIdentifiers != fresh {
		t.Fatalf("overlay: asin=%v name=%+v", dst.ASIN, dst.NameIdentifiers)
	}
}

// The scan carries a ripper's ASIN tag from the file to the book.
func TestProcessBooksParallel_CarriesTheFileTagASIN(t *testing.T) {
	store := withProcessBooksStore(t)
	stubSaver(t, store)
	ignoreMissingAudio(t)
	p := filepath.Join(t.TempDir(), "Dark Victory.mp3")
	if err := os.WriteFile(p, id3Frames([2]string{"TIT2", "Dark Victory"}, [2]string{"TXXX", "ASIN\x00B0RIPPER01"}), 0o600); err != nil {
		t.Fatal(err)
	}
	books := []Book{{FilePath: p, Format: ".mp3"}}
	if err := ProcessBooksParallel(context.Background(), books, 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if books[0].FileTagASIN != "B0RIPPER01" || books[0].ASIN != "" {
		t.Fatalf("FileTagASIN = %q, ASIN = %q; want B0RIPPER01 and none", books[0].FileTagASIN, books[0].ASIN)
	}
}
