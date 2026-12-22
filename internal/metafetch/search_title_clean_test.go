// file: internal/metafetch/search_title_clean_test.go
// guid: 44b34900-b0a0-4f80-9190-e93561794695

package metafetch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// Shapes from the 2026-12-22 no-match census (whole books every provider
// answered "nothing" for), with made-up titles: want is the first question.
func TestResolveSearchInputs_FileNameShapesAskTheBookName(t *testing.T) {
	for _, tc := range []struct{ name, raw, author, want, series, position string }{
		{"underscores for spaces, a slot and a track", "The_Harbor_System_Book_03_001", "Ada Penn", "The Harbor System", "The Harbor System", "3"},
		{"underscores for spaces", "Rivers_of_Ash", "Ada Penn", "Rivers of Ash", "", ""},
		{"series slot in parentheses", "Just Lanterns (The Harbor Series #3)", "Ada Penn", "Just Lanterns", "The Harbor Series", "3"},
		{"slot in parentheses, then a track", "Leaving Harbor (Lanternist 02) — 01", "Ada Penn", "Leaving Harbor", "Lanternist", "2"},
		{"file code", "EV01 Rivers of Ash", "Ada Penn", "Rivers of Ash", "", ""},
		{"spaced file code and track of total", "TMW 02 Winds Of Ash 001 - 99", "Ada Penn", "Winds Of Ash", "", ""},
		{"author lead and track", "Ada Penn - Quiet Peril - 01", "Ada Penn", "Quiet Peril - 01", "", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := fanoutHarness(t, &database.Book{ID: "b1", Title: tc.raw})
			in := svc.resolveSearchInputs(&database.Book{ID: "b1", Title: tc.raw}, tc.raw, tc.author, "")
			assert.Equal(t, tc.want, in.title)
			assert.Equal(t, tc.series, in.parsed.Series, "series")
			assert.Equal(t, tc.position, normPosition(in.parsed.Position), "position")
		})
	}
}

// Titles the cleaning must leave alone.
func TestCleanSearchTitle_LeavesTitlesAlone(t *testing.T) {
	for _, s := range []string{
		"Fahrenheit 451", "Apollo 13", "Area 51", "Catch-22", "2001: A Space Odyssey", "11/22/63",
		"Rogue Ascension 08", "Prism, Mirror, Lens 01", "The Witcher - 4", "Perry Example 001",
		"MI5 Rivers of Ash", "AK47 The Story of a Gun", "WW2 01", "USA 1984 Revisited",
		"Golden Harbor (Part 2)", "Golden Harbor (Disc 02)", "Golden Harbor (Winter 2019)", "Golden Harbor (Book 3)",
		"Golden Harbor (Harbor, Book 3)", "Harbor (Harbor Chronicles #2)", "Rivers (A Novel)",
		"000m_00s__058m_32s_51h", "77_copy1", "Some Book_copy179", "28_4", "snake_case",
		"Neal Example - Quiet Crash - 2 of 3", "Quiet Crash - 01", "",
	} {
		assert.Equal(t, s, cleanSearchTitle(s, "Ada Penn"), s)
	}
}

// Numbers the cleaning removed are not the book's own: an answer numbered 1
// is not vouched for by a track number.
func TestResolveSearchInputs_CleanedNumbersAreNotTheBooks(t *testing.T) {
	title := "TMW 02 Winds Of Ash 001 - 99"
	svc := fanoutHarness(t, &database.Book{ID: "b1", Title: title})
	in := svc.resolveSearchInputs(&database.Book{ID: "b1", Title: title}, title, "Ada Penn", "")
	c := newStrongCriteria(in.parsed, in.title, in.literal, "", in.author, localRuntime{})
	assert.Empty(t, c.allowedNums)
}

// "Quiet Peril - 01" and "Prism, Mirror, Lens 01": the zero-padded number is a
// track or a series position, and only the runtime can tell. The name is also
// asked without it, and an answer is kept only when it runs as long as the
// book does.
func TestSearchFanout_ZeroPaddedNumberIsAskedWithoutIt(t *testing.T) {
	whole := metadata.BookMetadata{Title: "Quiet Peril", Author: "Ada Penn", Series: "The Lantern Files", SeriesPosition: "3",
		ASIN: "B0TEST0301", DurationSec: 36000, CoverURL: "c"}
	for _, tc := range []struct {
		name, title string
		sec         int
		answers     metadata.BookMetadata
		found       bool
	}{
		{"whole book in one numbered file", "Ada Penn - Quiet Peril - 01", 36100, whole, true},
		{"no dash", "Quiet Peril 01", 36100, whole, true},
		{"track zero", "Quiet Peril 00", 36100, whole, true},
		{"one chapter of the book", "Quiet Peril 01", 1800, whole, false},
		{"close runtime is not enough", "Quiet Peril 01", 33000, whole, false},
		{"unknown runtime", "Quiet Peril 01", 0, whole, false},
		{"unpadded number is a position", "Quiet Peril 1", 36100, whole, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audible := audibleCatalog(tc.answers)
			var files []database.BookFile
			if tc.sec > 0 {
				files = []database.BookFile{{ID: "f1", BookID: "b1", Duration: database.Secs(tc.sec)}}
			}
			svc := fanoutHarnessFiles(t, &database.Book{ID: "b1", Title: tc.title}, files, audible)
			resp, err := svc.SearchMetadataForBookWithOptions("b1", tc.title, "Ada Penn", "", "", SearchOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.found, len(resp.Results) > 0, "calls: %v", audible.calls)
		})
	}
}

// A row fetched before the 2026-12-22 cleaning asked the same book's
// questions: its candidates stay valid and only its "nothing found" is
// re-asked. A title the cleaning leaves alone keeps its fingerprint.
func TestFingerprint_BeforeTitleCleaningIsPrior(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  fingerprintMatch
	}{
		{"Just Lanterns (The Harbor Series #3)", fingerprintPrior},
		{"The_Harbor_System_Book_03_001", fingerprintPrior},
		{"Prism, Mirror, Lens 01", fingerprintPrior},
		{"A Plain Title", fingerprintCurrent},
		{"Rogue Ascension 8", fingerprintCurrent},
	} {
		t.Run(tc.title, func(t *testing.T) {
			book := &database.Book{ID: "b1", Title: tc.title}
			svc := fanoutHarness(t, book)
			old := svc.resolveSearchInputsWith(book, tc.title, "Ada Penn", "", &resolveOpts{preClean: true}).fingerprint(tc.title)
			assert.Equal(t, tc.want, svc.matchSearchFingerprint(old, book, tc.title, "Ada Penn", ""))
			now := svc.resolveSearchInputs(book, tc.title, "Ada Penn", "").fingerprint(tc.title)
			assert.Equal(t, fingerprintCurrent, svc.matchSearchFingerprint(now, book, tc.title, "Ada Penn", ""))
		})
	}
}
