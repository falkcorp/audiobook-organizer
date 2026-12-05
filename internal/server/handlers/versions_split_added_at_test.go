// file: internal/server/handlers/versions_split_added_at_test.go
// version: 1.0.0
// guid: 3a7e1c95-6d2b-4f84-b0e9-8c5d2f1a7b63
// last-edited: 2026-12-03

package handlers_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// splitAddedAt is the source's date added in these tests: long before the
// split, so a new book stamped with the split time would show as new.
var splitAddedAt = time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)

// seedDatedSplitBook is seedSplitBook with the source dated splitAddedAt.
func seedDatedSplitBook(t *testing.T, store *database.PebbleStore, bookPath string, files ...string) (*database.Book, []string) {
	t.Helper()
	src, ids := seedSplitBook(t, store, bookPath, files...)
	added := splitAddedAt
	if _, err := store.ModifyBook(src.ID, func(b *database.Book) error { b.AddedAt = &added; return nil }); err != nil {
		t.Fatalf("date the source: %v", err)
	}
	return src, ids
}

// assertInheritsAddedAt checks the book holding path carries the source's
// date added while its own created_at is the split time.
func assertInheritsAddedAt(t *testing.T, store *database.PebbleStore, srcID, path string) {
	t.Helper()
	row, err := store.GetBookFileByPath(path)
	if err != nil || row == nil || row.BookID == srcID {
		t.Fatalf("row %s did not move off the source: %+v %v", path, row, err)
	}
	b := mustGetBook(t, store, row.BookID)
	if b.AddedAt == nil || !b.AddedAt.Equal(splitAddedAt) {
		t.Fatalf("new book %s AddedAt = %v, want the source's %v", b.ID, b.AddedAt, splitAddedAt)
	}
	if b.CreatedAt == nil || !b.CreatedAt.After(splitAddedAt) {
		t.Fatalf("new book %s created_at = %v, want its own (the split time)", b.ID, b.CreatedAt)
	}
}

// Each split mints a new book from files the user added with the source, so
// the new book keeps the source's date added: it is not a new arrival on
// AudioBooth's Recently Added shelf.
func TestSplits_NewBookKeepsTheSourcesDateAdded(t *testing.T) {
	t.Run("split version", func(t *testing.T) {
		store := openSplitStore(t)
		src, ids := seedDatedSplitBook(t, store, "/lib/Gotham", "/lib/Gotham/a/01.mp3", "/lib/Gotham/b/02.mp3")
		c, _, res := versionsCall(src.ID, `{"segment_ids":["`+ids[0]+`"]}`)
		handlers.NewVersionsHandler(store).SplitVersion(c)
		if code, body := res(); code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", code, body)
		}
		assertInheritsAddedAt(t, store, src.ID, "/lib/Gotham/a/01.mp3")
	})
	t.Run("split to books", func(t *testing.T) {
		store := openSplitStore(t)
		src, ids := seedDatedSplitBook(t, store, "/lib/Arkham", "/lib/Arkham/01 - Hush.mp3", "/lib/Arkham/02 - Silence.mp3")
		c, _, res := versionsCall(src.ID, `{"segment_ids":["`+ids[0]+`"]}`)
		handlers.NewVersionsHandler(store).SplitSegmentsToBooks(c)
		if code, body := res(); code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", code, body)
		}
		assertInheritsAddedAt(t, store, src.ID, "/lib/Arkham/01 - Hush.mp3")
	})
	t.Run("split to one book", func(t *testing.T) {
		store := openSplitStore(t)
		src, ids := seedDatedSplitBook(t, store, "/lib/Omnibus",
			"/lib/Omnibus/Book 1/01.mp3", "/lib/Omnibus/Book 1/02.mp3", "/lib/Other/03.mp3")
		w := runSplit(t, store, src.ID, ids[0], ids[1])
		if w.Code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
		}
		assertInheritsAddedAt(t, store, src.ID, "/lib/Omnibus/Book 1/01.mp3")
		if !strings.Contains(w.Body.String(), "Split") {
			t.Fatalf("unexpected body: %s", w.Body.String())
		}
	})
}
