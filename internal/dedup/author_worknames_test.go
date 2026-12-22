// file: internal/dedup/author_worknames_test.go
// guid: 8b70721d-2e32-4bce-9c69-5a5e8189beb6

package dedup

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestWorkNamedAuthors(t *testing.T) {
	ip := func(i int) *int { return &i }
	authors := []database.Author{
		{ID: 1, Name: "Terry Pratchett"},
		{ID: 2, Name: "Wyrd Sisters"},      // another author's title
		{ID: 3, Name: "Cobra Alliance"},    // a series
		{ID: 4, Name: "Brandon Sanderson"}, // a swapped series row names him
		{ID: 5, Name: "Mythos"},            // only its own books, titled with it
		{ID: 6, Name: "Timothy Zahn"},
		{ID: 7, Name: "Richard Dawkins", ASINs: []string{"B000RD0001"}}, // co-credited only, and a swapped row's title
	}
	books := []database.BookCore{
		{ID: "a", Title: "Wyrd Sisters", AuthorID: ip(1)},
		{ID: "b", Title: "Mort", AuthorID: ip(1), SeriesID: ip(9)},
		{ID: "c", Title: "Wyrd Sisters 03", AuthorID: ip(2)},
		{ID: "d", Title: "Cobra Guardian", AuthorID: ip(6), SeriesID: ip(7)},
		{ID: "e", Title: "Track 1", AuthorID: ip(3)},
		{ID: "f", Title: "The Way of Kings", AuthorID: ip(4)},
		{ID: "g", Title: "Stray", AuthorID: ip(6), SeriesID: ip(8)},
		{ID: "i", Title: "Richard Dawkins", AuthorID: ip(6)},
		{ID: "h", Title: "Mythos", AuthorID: ip(5)},
	}
	series := []database.Series{{ID: 7, Name: "Cobra Alliance"}, {ID: 8, Name: "Brandon Sanderson"}, {ID: 9, Name: "Discworld"}}
	got := WorkNamedAuthors(authors, books, series, authority.Empty())
	for id, want := range map[int]bool{1: false, 2: true, 3: true, 4: false, 5: true, 6: false, 7: false} {
		if got[id] != want {
			t.Errorf("author %d (%s): got %v, want %v", id, authors[id-1].Name, got[id], want)
		}
	}
}
