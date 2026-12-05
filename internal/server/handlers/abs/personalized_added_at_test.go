// file: internal/server/handlers/abs/personalized_added_at_test.go
// version: 1.0.0
// guid: 2d7a9f40-5c1e-4b83-a6d2-8e0f3b71c594
// last-edited: 2026-12-02

package abs_test

import (
	"slices"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// An organize copy is a new primary row stamped created_at = organize time.
// Until 2026-12-02 Recently Added ordered by created_at, so organizing a batch
// of old books put every one of them at the top of the shelf. These tests pin
// that the shelf, and the addedAt every item emits, read when the book was
// ADDED (Book.EffectiveAddedAt: AddedAt, falling back to CreatedAt).

// addShelfCopy adds a visible organize copy: created now-ish (newer than every
// fixture book), carrying addedAt as the source's added time.
func addShelfCopy(t *testing.T, f *shelfFixture, id, title string, created, added time.Time) {
	t.Helper()
	strp := func(s string) *string { return &s }
	boolp := func(b bool) *bool { return &b }
	intp := func(i int) *int { return &i }
	b := &database.Book{
		ID: id, Title: title,
		LibraryState: strp("organized"), IsPrimaryVersion: boolp(true),
		CreatedAt: &created, AddedAt: &added, UpdatedAt: &created, Duration: intp(600),
	}
	f.lib.addBook(b, []database.BookFile{{
		ID: id + "-f", BookID: id, FilePath: "/nonexistent/" + id + ".m4b",
		FileSize: 1000, Duration: database.Secs(600), Format: "m4b",
	}}, nil)
	s, err := f.lib.MintOrGetSyncID(id)
	if err != nil {
		t.Fatal(err)
	}
	f.sync[id] = s
}

// A copy of a book added long ago stays off the shelf however new its row is;
// a copy of a book added just now heads it, and both emit their ADDED time.
func TestPersonalized_RecentlyAddedOrdersAnOrganizeCopyByItsSourceAddedTime(t *testing.T) {
	f := newShelfFixture(t)
	newestFixture := f.at[shelfBookID(shelfFixtureVisible-1)]
	organizedAt := newestFixture.Add(48 * time.Hour) // newer than every row

	// Added a year before every fixture book, organized today.
	oldAdded := f.at[shelfBookID(0)].Add(-365 * 24 * time.Hour)
	addShelfCopy(t, f, "copy-old", "Batman: The Long Halloween", organizedAt, oldAdded)
	// Added half an hour after the newest fixture book, organized today.
	newAdded := newestFixture.Add(30 * time.Minute)
	addShelfCopy(t, f, "copy-new", "Batman: Year One", organizedAt.Add(time.Minute), newAdded)

	got := f.shelves(t)["recently-added"]
	want := []string{f.sync["copy-new"]}
	for i := shelfFixtureVisible - 1; i >= shelfFixtureVisible-9; i-- {
		want = append(want, f.sync[shelfBookID(i)])
	}
	if ids := entityIDs(got); !slices.Equal(ids, want) {
		t.Fatalf("recently-added = %v\nwant the copy added just now first, then the nine newest fixture books, and NOT the copy of the old book: %v", ids, want)
	}
	if addedAt, _ := got[0]["addedAt"].(float64); int64(addedAt) != newAdded.UnixMilli() {
		t.Fatalf("copy addedAt = %v, want %d (its source's added time, not its organize time %d)",
			addedAt, newAdded.UnixMilli(), organizedAt.UnixMilli())
	}
	// A book with no AddedAt still emits its CreatedAt: the fallback.
	if addedAt, _ := got[1]["addedAt"].(float64); int64(addedAt) != newestFixture.UnixMilli() {
		t.Fatalf("fixture addedAt = %v, want its CreatedAt %d", addedAt, newestFixture.UnixMilli())
	}
}
