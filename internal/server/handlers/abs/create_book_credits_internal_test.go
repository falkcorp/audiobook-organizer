// file: internal/server/handlers/abs/create_book_credits_internal_test.go
// version: 1.0.0
// guid: 7a3d1c58-92e4-4f0b-b6a1-5d8e2f9c0a47
// last-edited: 2026-12-03

package abs

import (
	"context"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// syncIdentityStub answers the three identity calls loadOneItemView makes with
// a stable id per book, so the mapper runs over a real Pebble store without the
// sync-identity keyspace.
type syncIdentityStub struct{ IdentityStore }

func (syncIdentityStub) MintOrGetSyncID(bookID string) (string, error) { return "sync-" + bookID, nil }
func (syncIdentityStub) ResolveSyncItem(syncID string) (*database.SyncItem, error) {
	return &database.SyncItem{SyncID: syncID}, nil
}
func (syncIdentityStub) MintOrGetSyncFileIDs(string, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

// A book created through CreateBook alone, with two ordered authors and a
// narrator, reaches the ABS item mapper with both authors in order: the mapper
// reads the credit rows only (GetAuthorsByBookIDs), so a CreateBook that left
// them unwritten showed an empty author on AudioBooth (15,435 books on prod,
// 2026-12-03). A book created with only an AuthorID (the scanner's
// single-author shape) shows that author.
func TestMapper_ShowsTheAuthorsCreateBookCredited(t *testing.T) {
	ps, err := database.NewPebbleStoreInMemory(t.TempDir() + "/cbc.pebble")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = ps.Close() })

	bruce, err := ps.CreateAuthor("Bruce Wayne")
	if err != nil {
		t.Fatal(err)
	}
	selina, err := ps.CreateAuthor("Selina Kyle")
	if err != nil {
		t.Fatal(err)
	}
	two, err := ps.CreateBook(&database.Book{
		Title: "Batman: Year One", FilePath: "/tmp/cbc-abs-two.m4b", AuthorID: &bruce.ID,
		Authors: []database.BookAuthor{
			{AuthorID: bruce.ID, Role: "author", Position: 0},
			{AuthorID: selina.ID, Role: "co-author", Position: 1},
		},
		Narrator: func() *string { s := "Alfred Pennyworth"; return &s }(),
	})
	if err != nil {
		t.Fatal(err)
	}
	one, err := ps.CreateBook(&database.Book{Title: "Nightwing: Year One", FilePath: "/tmp/cbc-abs-one.m4b", AuthorID: &selina.ID})
	if err != nil {
		t.Fatal(err)
	}

	h := &Handler{library: ps, identity: syncIdentityStub{}}
	views, err := h.loadItemViews(context.Background(), []database.Book{*two, *one})
	if err != nil {
		t.Fatalf("loadItemViews: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("got %d views, want 2", len(views))
	}

	md := h.metadata(&views[0])
	if md.AuthorName != "Bruce Wayne, Selina Kyle" {
		t.Errorf("authorName = %q, want %q", md.AuthorName, "Bruce Wayne, Selina Kyle")
	}
	if len(md.Authors) != 2 || md.Authors[0].Name != "Bruce Wayne" || md.Authors[1].Name != "Selina Kyle" {
		t.Errorf("authors = %+v, want Bruce Wayne then Selina Kyle", md.Authors)
	}
	if len(md.Narrators) != 1 || md.Narrators[0] != "Alfred Pennyworth" {
		t.Errorf("narrators = %v, want [Alfred Pennyworth]", md.Narrators)
	}

	md = h.metadata(&views[1])
	if md.AuthorName != "Selina Kyle" || len(md.Authors) != 1 {
		t.Errorf("single-author book: authorName = %q authors = %+v, want Selina Kyle", md.AuthorName, md.Authors)
	}
}
