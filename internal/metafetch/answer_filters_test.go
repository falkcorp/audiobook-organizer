// file: internal/metafetch/answer_filters_test.go
// guid: 6a895c64-df60-4df3-8b48-bdd222c7f1a1

package metafetch

import (
	"testing"

	"github.com/stretchr/testify/assert"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// Right answers the filters threw away in the 2026-12-23 run over 260 books,
// with made-up names, and the siblings they must still refuse.
func TestKeepAnchored_ReadsTheAnswerTheWayItIsListed(t *testing.T) {
	for _, tc := range []struct {
		name, title, series, people string
		r                           metadata.BookMetadata
		kept                        bool
	}{
		{"name in the subtitle", "In Quiet Peace", "The Saga of Ada the Bold", "Ada Penn",
			metadata.BookMetadata{Title: "The Saga of Ada the Bold, Vol. 8", Subtitle: "In Quiet Peace", Author: "Ada Penn"}, true},
		{"another subtitle", "In Quiet Peace", "The Saga of Ada the Bold", "Ada Penn",
			metadata.BookMetadata{Title: "The Saga of Ada the Bold, Vol. 7", Subtitle: "Ut Lantern", Author: "Ada Penn"}, false},
		{"series word only in the series", "Lantern Files Harbor", "", "Ada Penn",
			metadata.BookMetadata{Title: "Harbor", Series: "The Lantern Files", Author: "Ada Penn"}, true},
		{"sibling: every word is the series'", "Savage Lantern", "", "Ada Penn",
			metadata.BookMetadata{Title: "First Contact", Series: "Savage Lantern", Author: "Ada Penn"}, false},
		{"hyphen theirs", "Iron Weapon Rising", "", "Ada Penn", metadata.BookMetadata{Title: "Iron-Weapon Rising", Author: "Ada Penn"}, true},
		{"hyphen ours", "Iron-Weapon Rising", "", "Ada Penn", metadata.BookMetadata{Title: "Iron Weapon Rising", Author: "Ada Penn"}, true},
		{"half of a hyphenated word", "Iron-Weapon", "", "Ada Penn", metadata.BookMetadata{Title: "Iron Harbor", Author: "Ada Penn"}, false},
		{"curly apostrophe in the title", "The Builder's Boat", "", "Ada Penn", metadata.BookMetadata{Title: "The Builder’s Boat", Author: "Ada Penn"}, true},
		{"author in one word", "Quiet Flame Rising", "", "pen ada", metadata.BookMetadata{Title: "Quiet Flame Rising", Author: "penada"}, true},
		{"curly apostrophe in the author", "Wild", "", "Meg O'Brien", metadata.BookMetadata{Title: "Wild", Author: "Meg O’Brien"}, true},
		{"another author", "Wild", "", "Meg O'Brien", metadata.BookMetadata{Title: "Wild", Author: "Ada O’Brien"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keepAnchored([]metadata.BookMetadata{tc.r}, anchorWords(tc.title, tc.series), tc.people)
			assert.Equal(t, tc.kept, len(got) == 1)
		})
	}
}

// "Book 09" and a provider's "9" are one position.
func TestKeepSeriesSlot_ZeroPaddedPosition(t *testing.T) {
	r := []metadata.BookMetadata{{Title: "He Who Sails", Series: "He Who Sails", SeriesPosition: "9"}}
	for _, pos := range []string{"09", "9", "9.0"} {
		assert.Len(t, keepSeriesSlot(r, "He Who Sails", pos), 1, pos)
		assert.Len(t, keepSlotOrNamed(r, "He Who Sails", pos), 1, pos)
	}
	assert.Empty(t, keepSeriesSlot(r, "He Who Sails", "08"))
	assert.Empty(t, keepSlotOrNamed(r, "He Who Sails", "90"))
}

// The strong gate reads hyphens the same way, so such an answer still ends the
// questions.
func TestStrongCriteria_HyphenatedTitleAgrees(t *testing.T) {
	title := "Iron Weapon Rising"
	svc := fanoutHarness(t, &database.Book{ID: "b1", Title: title})
	in := svc.resolveSearchInputs(&database.Book{ID: "b1", Title: title}, title, "Ada Penn", "")
	c := newStrongCriteria(in.parsed, in.title, in.literal, "", in.author, localRuntime{})
	assert.True(t, c.titleAgrees(metadata.BookMetadata{Title: "Iron-Weapon Rising"}))
	assert.False(t, c.titleAgrees(metadata.BookMetadata{Title: "Iron-Harbor Rising"}))
}
