// file: internal/search/document_added_at_test.go
// version: 1.0.0
// guid: 8d4b2f61-3c7a-4e95-a1d8-6f0c9e3b5a27
// last-edited: 2026-12-03

package search

import (
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// date_added is when the user added the book (Book.EffectiveAddedAt): an
// organize copy dated by the added-at backfill indexes its source's date, and
// a book with no AddedAt keeps indexing its created_at.
func TestBookToDoc_DateAddedIsTheEffectiveAddedTime(t *testing.T) {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	added := time.Date(2023, 5, 1, 8, 0, 0, 0, time.FixedZone("", -5*3600))

	copyDoc := BookToDocWithRelations(&database.Book{ID: "b1", Title: "Batman: Hush", CreatedAt: &created, AddedAt: &added}, nil)
	if copyDoc.DateAdded == nil || !copyDoc.DateAdded.Equal(added) || copyDoc.DateAdded.Location() != time.UTC {
		t.Fatalf("copy: DateAdded = %v, want %v in UTC", copyDoc.DateAdded, added)
	}
	plainDoc := BookToDocWithRelations(&database.Book{ID: "b2", Title: "Batman: Year One", CreatedAt: &created}, nil)
	if plainDoc.DateAdded == nil || !plainDoc.DateAdded.Equal(created) {
		t.Fatalf("no AddedAt: DateAdded = %v, want created_at %v", plainDoc.DateAdded, created)
	}
}
