// file: internal/organizer/first_placement_test.go
// guid: 1d342e3a-98b3-4677-a3c9-af985199de41

package organizer

import (
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A post-scan pass brings in visible books that were never organized, and
// nothing else. A full organize still places a hidden book whose version group
// lost its visible one, unless a version is in the trash.
func TestFilter_FirstPlacementOnly(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	out := t.TempDir()
	add := func(id, state, group string, primary *bool) database.Book {
		b := addInPlaceBook(t, store, id, "Title "+id, filepath.Join(out, id+".mp3"), filled(100, 1), nil, 0)
		b.LibraryState, b.IsPrimaryVersion = &state, primary
		if group != "" {
			b.VersionGroupID = &group
		}
		b, err := store.UpdateBook(b.ID, b)
		if err != nil {
			t.Fatal(err)
		}
		return *b
	}
	books := []database.Book{
		add("new", "imported", "", nil),
		add("small", "suspicious", "", new(true)),
		add("before", "organized_source", "", new(true)),
		add("outside", "organized", "", new(true)),
		add("orphan", "imported", "g1", new(false)),
		add("source", "organized_source", "g2", new(false)),
	}
	trashed := add("copy", "organized", "g2", new(true))
	trashed.MarkedForDeletion = new(true)
	if _, err := store.UpdateBook(trashed.ID, &trashed); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name          string
		scan          bool
		want          []string
		placed, trash int
	}{
		{"after a scan", true, []string{"Title new", "Title small"}, 2, 0},
		{"full organize", false, []string{"Title new", "Title small", "Title before", "Title outside", "Title orphan"}, 0, 1},
	} {
		todo, _, held := svc.filterBooksNeedingOrganization(books, &noopLogger{}, filterOptions{keepPlacedBooks: c.scan})
		var got []string
		for _, b := range todo {
			got = append(got, b.Title)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
			}
		}
		if n := held.counts(); n[OutcomeAlreadyPlaced] != c.placed || n[OutcomeCopyInTrash] != c.trash {
			t.Fatalf("%s: held %v", c.name, n)
		}
	}
}
