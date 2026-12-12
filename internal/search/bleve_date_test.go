// file: internal/search/bleve_date_test.go
// guid: e5b81c3a-2d97-4f06-8a14-9c07d3f1b6e2

package search

import (
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// dateTestNow is the fixed instant the date index tests resolve relative terms
// against.
var dateTestNow = time.Date(2026, time.October, 18, 12, 0, 0, 0, time.UTC)

func dayAgo(n int) *time.Time {
	t := dateTestNow.AddDate(0, 0, -n)
	return &t
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTranslate_DateTermErrorsAreReported(t *testing.T) {
	for q, want := range map[string]string{
		"date_added:>30d":     "-30d",
		"date_added:>-30x":    "invalid date",
		"date_added:garbage":  "invalid date",
		"date_added:-1y..30d": "-30d",
		"modified:<yesterday": "invalid date",
	} {
		ast, err := ParseQuery(q)
		if err != nil {
			t.Fatalf("parse %q: %v", q, err)
		}
		_, _, terr := TranslateAt(ast, dateTestNow)
		if terr == nil || !strings.Contains(terr.Error(), want) {
			t.Errorf("Translate(%q) error = %v, want one containing %q", q, terr, want)
		}
	}
}

// The date fields are known to the index: an unknown field under a NOT would
// otherwise answer the whole library (see field_routing.go).
func TestIsIndexedField_DateFields(t *testing.T) {
	for _, f := range []string{"date_added", "added", "date_modified", "modified", "last_played"} {
		if !IsIndexedField(f) {
			t.Errorf("IsIndexedField(%q) = false", f)
		}
	}
	if IsIndexedField("itunes_last_played") {
		t.Error("itunes_last_played is sort-only and not indexed")
	}
}

// The projection fills the dates from the Book row and leaves them empty when the
// row has none, so a book with no timestamp is not indexed at year 1.
func TestBookToDocCore_Dates(t *testing.T) {
	created := time.Date(2026, 9, 1, 8, 0, 0, 0, time.FixedZone("x", 3600))
	updated := time.Date(2026, 9, 2, 8, 0, 0, 0, time.UTC)
	doc := bookToDocCore(&database.Book{ID: "b1", Title: "T", CreatedAt: &created, UpdatedAt: &updated}, 0)
	if doc.DateAdded == nil || !doc.DateAdded.Equal(created) || doc.DateAdded.Location() != time.UTC {
		t.Errorf("DateAdded = %v, want %v in UTC", doc.DateAdded, created)
	}
	if doc.DateModified == nil || !doc.DateModified.Equal(updated) {
		t.Errorf("DateModified = %v, want %v", doc.DateModified, updated)
	}
	empty := bookToDocCore(&database.Book{ID: "b2", Title: "T"}, 0)
	if empty.DateAdded != nil || empty.DateModified != nil {
		t.Errorf("a book with no timestamps must carry no dates, got %v / %v", empty.DateAdded, empty.DateModified)
	}
	var zero time.Time
	z := bookToDocCore(&database.Book{ID: "b3", Title: "T", CreatedAt: &zero, UpdatedAt: &zero}, 0)
	if z.DateAdded != nil || z.DateModified != nil {
		t.Errorf("a zero timestamp must carry no date, got %v / %v", z.DateAdded, z.DateModified)
	}
}

// ── mapping version (the one-time reindex) ──────────────────────────────────
