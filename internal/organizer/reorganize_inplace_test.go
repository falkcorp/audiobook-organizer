// file: internal/organizer/reorganize_inplace_test.go
// guid: 7a1c9e4b-2f6d-4a83-9e0c-5b8d3f7a1c62

package organizer

import (
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/mock"
)

// ---------------------------------------------------------------------------
// Regression: ReOrganizeInPlace must not silently swallow a book_files
// UpdateBookFile failure after the physical directory move has already
// succeeded. Before the fix, the error was discarded (`_ = ...`) and no
// rescan was triggered, leaving the DB row pointing at the now-nonexistent
// old path until a manual rescan. The fix marks the book NeedsRescan so it
// self-heals on the next library scan.
// ---------------------------------------------------------------------------

func TestReOrganizeInPlace_UpdateBookFileError_MarksNeedsRescan(t *testing.T) {
	rootDir := t.TempDir()
	libroot.SetForTest(t, rootDir)
	config.ReplaceForTest(config.Config{
		FolderNamingPattern: "{author}/{title}",
		FileNamingPattern:   "{title}",
	})

	oldPath := filepath.Join(rootDir, "src")
	if err := os.MkdirAll(oldPath, 0775); err != nil {
		t.Fatalf("setup: mkdir oldPath: %v", err)
	}
	childFile := filepath.Join(oldPath, "ch1.mp3")
	if err := os.WriteFile(childFile, []byte("audio"), 0644); err != nil {
		t.Fatalf("setup: write child file: %v", err)
	}

	book := &database.Book{
		ID:       "book-1",
		Title:    "NewTitle",
		FilePath: oldPath,
		Author:   &database.Author{Name: "NewAuthor"},
	}

	mockStore := newMockStore(t)
	mockStore.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
	mockStore.On("GetBookByID", "book-1").Return(book, nil)
	mockStore.On("UpdateBook", "book-1", mock.AnythingOfType("*store.Book")).Return(book, nil)
	mockStore.On("GetBookFiles", "book-1").Return([]database.BookFile{
		{ID: "bf-1", FilePath: childFile},
	}, nil)
	mockStore.On("UpdateBookFile", "bf-1", mock.AnythingOfType("*store.BookFile")).
		Return(fmt.Errorf("simulated db write failure"))
	mockStore.On("MarkNeedsRescan", "book-1").Return(nil)

	svc := NewService(mockStore)
	log := &noopLogger{}

	newPath, err := svc.ReOrganizeInPlace(book, log)
	if err != nil {
		t.Fatalf("ReOrganizeInPlace returned error: %v", err)
	}
	if newPath == oldPath {
		t.Fatalf("expected target path to differ from old path, got %q", newPath)
	}
	if _, statErr := os.Stat(newPath); statErr != nil {
		t.Fatalf("expected moved directory at %s: %v", newPath, statErr)
	}

	mockStore.AssertCalled(t, "MarkNeedsRescan", "book-1")
}

// ---------------------------------------------------------------------------
// Control: when UpdateBookFile succeeds, ReOrganizeInPlace must NOT mark the
// book for rescan (proves the new call is gated on the failure, not
// unconditional — a test that passed before and after the fix would prove
// nothing).
// ---------------------------------------------------------------------------

func TestReOrganizeInPlace_UpdateBookFileSuccess_NoRescan(t *testing.T) {
	rootDir := t.TempDir()
	libroot.SetForTest(t, rootDir)
	config.ReplaceForTest(config.Config{
		FolderNamingPattern: "{author}/{title}",
		FileNamingPattern:   "{title}",
	})

	oldPath := filepath.Join(rootDir, "src2")
	if err := os.MkdirAll(oldPath, 0775); err != nil {
		t.Fatalf("setup: mkdir oldPath: %v", err)
	}
	childFile := filepath.Join(oldPath, "ch1.mp3")
	if err := os.WriteFile(childFile, []byte("audio"), 0644); err != nil {
		t.Fatalf("setup: write child file: %v", err)
	}

	book := &database.Book{
		ID:       "book-2",
		Title:    "OtherTitle",
		FilePath: oldPath,
		Author:   &database.Author{Name: "OtherAuthor"},
	}

	mockStore := newMockStore(t)
	mockStore.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
	mockStore.On("GetBookByID", "book-2").Return(book, nil)
	mockStore.On("UpdateBook", "book-2", mock.AnythingOfType("*store.Book")).Return(book, nil)
	mockStore.On("GetBookFiles", "book-2").Return([]database.BookFile{
		{ID: "bf-2", FilePath: childFile},
	}, nil)
	mockStore.On("UpdateBookFile", "bf-2", mock.AnythingOfType("*store.BookFile")).Return(nil)

	svc := NewService(mockStore)
	log := &noopLogger{}

	if _, err := svc.ReOrganizeInPlace(book, log); err != nil {
		t.Fatalf("ReOrganizeInPlace returned error: %v", err)
	}

	mockStore.AssertNotCalled(t, "MarkNeedsRescan", mock.Anything)
}

// TestReOrganizeInPlace_SingleFile_UpdatesBookFileRow pins the download-breakage
// fix: a SINGLE-FILE book that moves must have its book_file row repointed to the
// new path. Before 2026-09-05 the row update ran only for directory books, so the
// row kept the pre-move path and the download/stream endpoint 404'd on every
// single-file book an apply had renamed.
func TestReOrganizeInPlace_SingleFile_UpdatesBookFileRow(t *testing.T) {
	rootDir := t.TempDir()
	libroot.SetForTest(t, rootDir)
	config.ReplaceForTest(config.Config{
		FolderNamingPattern: "{author}/{title}",
		FileNamingPattern:   "{title}",
	})

	// A real single audio file living at a "wrong" path under the library root.
	oldDir := filepath.Join(rootDir, "Old Folder")
	if err := os.MkdirAll(oldDir, 0775); err != nil {
		t.Fatalf("setup: mkdir: %v", err)
	}
	oldPath := filepath.Join(oldDir, "old.mp3")
	if err := os.WriteFile(oldPath, []byte("audio"), 0644); err != nil {
		t.Fatalf("setup: write file: %v", err)
	}

	book := &database.Book{
		ID:       "book-sf",
		Title:    "NewTitle",
		FilePath: oldPath,
		Author:   &database.Author{Name: "NewAuthor"},
	}

	var wroteRow *database.BookFile
	mockStore := newMockStore(t)
	mockStore.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
	mockStore.On("GetBookByID", "book-sf").Return(book, nil)
	mockStore.On("UpdateBook", "book-sf", mock.AnythingOfType("*store.Book")).Return(book, nil)
	mockStore.On("GetBookFiles", "book-sf").Return([]database.BookFile{
		{ID: "bf-sf", FilePath: oldPath},
	}, nil)
	mockStore.On("UpdateBookFile", "bf-sf", mock.AnythingOfType("*store.BookFile")).
		Run(func(args mock.Arguments) { wroteRow = args.Get(1).(*database.BookFile) }).
		Return(nil)

	svc := NewService(mockStore)
	log := &noopLogger{}

	newPath, err := svc.ReOrganizeInPlace(book, log)
	if err != nil {
		t.Fatalf("ReOrganizeInPlace: %v", err)
	}
	if newPath == oldPath {
		t.Fatalf("expected the book to move; target == source == %s", oldPath)
	}
	if wroteRow == nil {
		t.Fatal("UpdateBookFile was never called — the single-file row was left pointing at the old path")
	}
	if wroteRow.FilePath != newPath {
		t.Fatalf("row repointed to %q, want the moved-to path %q", wroteRow.FilePath, newPath)
	}
	// The bytes must actually be at the path the row now names.
	if _, statErr := os.Stat(wroteRow.FilePath); statErr != nil {
		t.Fatalf("row points at %q but nothing is there: %v", wroteRow.FilePath, statErr)
	}
	mockStore.AssertNotCalled(t, "MarkNeedsRescan", mock.Anything)
}

// TestReOrganizeInPlace_DirectoryPrefix_DoesNotRewriteSibling pins the separator
// in the directory prefix match: a book at ".../Book 2" must not drag a sibling
// row at ".../Book 20/..." along with it. Without the trailing separator,
// HasPrefix(".../Book 20/x", ".../Book 2") is true and the sibling's path is
// corrupted.
func TestReOrganizeInPlace_DirectoryPrefix_DoesNotRewriteSibling(t *testing.T) {
	rootDir := t.TempDir()
	libroot.SetForTest(t, rootDir)
	config.ReplaceForTest(config.Config{
		FolderNamingPattern: "{author}/{title}",
		FileNamingPattern:   "{title}",
	})

	oldPath := filepath.Join(rootDir, "Book 2") // the directory book that moves
	if err := os.MkdirAll(oldPath, 0775); err != nil {
		t.Fatalf("setup: mkdir: %v", err)
	}
	child := filepath.Join(oldPath, "ch1.mp3")
	if err := os.WriteFile(child, []byte("audio"), 0644); err != nil {
		t.Fatalf("setup: write child: %v", err)
	}
	sibling := filepath.Join(rootDir, "Book 20", "ch1.mp3") // shares the "Book 2" prefix

	book := &database.Book{
		ID:       "book-dir",
		Title:    "NewTitle",
		FilePath: oldPath,
		Author:   &database.Author{Name: "NewAuthor"},
	}

	var updated []string
	mockStore := newMockStore(t)
	mockStore.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
	mockStore.On("GetBookByID", "book-dir").Return(book, nil)
	mockStore.On("UpdateBook", "book-dir", mock.AnythingOfType("*store.Book")).Return(book, nil)
	mockStore.On("GetBookFiles", "book-dir").Return([]database.BookFile{
		{ID: "child", FilePath: child},
		{ID: "sibling", FilePath: sibling},
	}, nil)
	mockStore.On("UpdateBookFile", mock.Anything, mock.AnythingOfType("*store.BookFile")).
		Run(func(args mock.Arguments) { updated = append(updated, args.Get(0).(string)) }).
		Return(nil)

	svc := NewService(mockStore)
	if _, err := svc.ReOrganizeInPlace(book, &noopLogger{}); err != nil {
		t.Fatalf("ReOrganizeInPlace: %v", err)
	}
	for _, id := range updated {
		if id == "sibling" {
			t.Fatalf("the sibling row ('Book 20') was rewritten by a 'Book 2' move — prefix separator missing")
		}
	}
	if len(updated) != 1 || updated[0] != "child" {
		t.Fatalf("expected only the child row rewritten, got %v", updated)
	}
}

// A single-file book whose one row does not name the book's file. When the
// row's own path is gone it has only drifted, and the move repoints it. When it
// names a file that is there, or its size contradicts the book's file, or the
// book has several rows, the file is not moved: until 2026-12-24 it was, and no
// row pointed at it afterwards.
func TestReOrganizeInPlace_SingleFile_RowNamesAnotherPath(t *testing.T) {
	const audio = "audio"
	gone, there := "gone.mp3", "there.mp3"
	for _, tc := range []struct {
		name  string
		rows  []database.BookFile
		moved bool
	}{
		{"one row, its file is gone", []database.BookFile{{ID: "bf", FilePath: gone, FileSize: int64(len(audio)), Missing: true}}, true},
		{"one row, its file is gone, other size", []database.BookFile{{ID: "bf", FilePath: gone, FileSize: 99}}, false},
		{"one row, its file is gone, size unknown", []database.BookFile{{ID: "bf", FilePath: gone}}, false},
		{"one row, its file is there", []database.BookFile{{ID: "bf", FilePath: there}}, false},
		{"two rows, one still there", []database.BookFile{{ID: "bf", FilePath: gone, Missing: true}, {ID: "bf2", FilePath: there}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootDir := t.TempDir()
			libroot.SetForTest(t, rootDir)
			config.ReplaceForTest(config.Config{FolderNamingPattern: "{author}/{title}", FileNamingPattern: "{title}"})
			oldPath := filepath.Join(rootDir, "Old Folder", "old.mp3")
			if err := os.MkdirAll(filepath.Dir(oldPath), 0775); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{oldPath, filepath.Join(rootDir, there)} {
				if err := os.WriteFile(f, []byte(audio), 0644); err != nil {
					t.Fatal(err)
				}
			}
			rows := make([]database.BookFile, len(tc.rows))
			for i, r := range tc.rows {
				r.FilePath = filepath.Join(rootDir, r.FilePath)
				rows[i] = r
			}

			book := &database.Book{ID: "book-stale", Title: "NewTitle", FilePath: oldPath, Author: &database.Author{Name: "NewAuthor"}}
			store := newMockStore(t)
			store.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
			store.On("GetBookByID", "book-stale").Return(book, nil).Maybe()
			store.On("UpdateBook", "book-stale", mock.AnythingOfType("*store.Book")).Return(book, nil).Maybe()
			store.On("GetBookFiles", "book-stale").Return(rows, nil)
			var updated []database.BookFile
			store.On("UpdateBookFile", mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
				updated = append(updated, *a.Get(1).(*database.BookFile))
			}).Return(nil).Maybe()

			target, err := NewService(store).ReOrganizeInPlace(book, &noopLogger{})
			if tc.moved {
				if err != nil {
					t.Fatalf("ReOrganizeInPlace: %v", err)
				}
				if len(updated) != 1 || updated[0].ID != "bf" || updated[0].FilePath != target || updated[0].Missing {
					t.Fatalf("the row must follow the file to %s, got %+v", target, updated)
				}
				if _, err := os.Stat(target); err != nil {
					t.Fatal(err)
				}
				return
			}
			var conflict *DestinationConflictError
			if !errors.As(err, &conflict) || conflict.Category != OutcomeFileRecordMismatch {
				t.Fatalf("err = %v, want %s", err, OutcomeFileRecordMismatch)
			}
			if _, err := os.Stat(oldPath); err != nil {
				t.Fatalf("the refused file moved: %v", err)
			}
			if len(updated) != 0 {
				t.Fatalf("a refused move wrote rows: %+v", updated)
			}
		})
	}
}

func TestIsCopyNameOf(t *testing.T) {
	const target = "/lib/A/Book.m4b"
	for path, want := range map[string]bool{
		"/lib/A/Book_copy1.m4b": true, "/lib/A/Book_copy12.m4b": true,
		target: false, "/lib/A/Book_copy.m4b": false, "/lib/A/Book_copy0.m4b": false, "/lib/A/Book_copy01.m4b": false,
		"/lib/A/Book_copy-1.m4b": false, "/lib/A/Book_copy1.mp3": false, "/lib/B/Book_copy1.m4b": false, "/lib/A/Book_copy1_copy2.m4b": false,
	} {
		if got := isCopyNameOf(path, target); got != want {
			t.Errorf("isCopyNameOf(%s) = %v, want %v", path, got, want)
		}
	}
}

// KeepPlacedBooks holds an organized library book at its path; one that was
// never organized still gets its first placement, and without the option both
// are moved.
func TestFilter_KeepPlacedBooks(t *testing.T) {
	rootDir := t.TempDir()
	libroot.SetForTest(t, rootDir)
	config.ReplaceForTest(config.Config{FolderNamingPattern: "{author}/{title}", FileNamingPattern: "{title}", SupportedExtensions: []string{".mp3"}})
	organized, imported := "organized", "imported"
	books := []database.Book{
		{ID: "placed", Title: "One", FilePath: filepath.Join(rootDir, "x", "one.mp3"), LibraryState: &organized, Author: &database.Author{Name: "A"}},
		{ID: "new", Title: "Two", FilePath: filepath.Join(rootDir, "x", "two.mp3"), LibraryState: &imported, Author: &database.Author{Name: "A"}},
	}
	store := newMockStore(t)
	store.On("GetBookAuthors", mock.Anything).Return(nil, nil).Maybe()
	svc := NewService(store)

	todo, _, held := svc.filterBooksNeedingOrganization(books, &noopLogger{}, filterOptions{keepPlacedBooks: true})
	if len(todo) != 1 || todo[0].ID != "new" || held.counts()[OutcomeAlreadyPlaced] != 1 {
		t.Fatalf("todo = %+v, held = %v", todo, held.counts())
	}
	todo, _, held = svc.filterBooksNeedingOrganization(books, &noopLogger{}, filterOptions{})
	if len(todo) != 2 || held.counts()[OutcomeAlreadyPlaced] != 0 {
		t.Fatalf("without the option: todo = %+v, held = %v", todo, held.counts())
	}
}
