// file: internal/scanner/scan_credit_hold_test.go
// guid: 67e6b835-7c6f-4856-b022-2df74063a8b3

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A rescan fills a missing narrator, publisher, language or ASIN from the file
// and never replaces one the book has.
func TestRescan_FillsCreditsAndReplacesNone(t *testing.T) {
	for _, tc := range []struct{ name, narrator, publisher, language, asin, wantNarrator, wantPublisher, wantLanguage, wantASIN string }{
		{"stored values stay", "Suzy Jackson", "GraphicAudio", "German", "B09S7HHR81", "Suzy Jackson", "GraphicAudio", "German", "B09S7HHR81"},
		{"gaps are filled", "", "", "", "", "From File", "File House", "English", "B07TZKT8WS"},
		{"stand-ins are filled", "read by narrator", "unknown", "", "", "From File", "File House", "English", "B07TZKT8WS"},
		{"another stand-in", "not specified", "Unknown", "", "", "From File", "File House", "English", "B07TZKT8WS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			config.SetForTest(func(c *config.Config) {
				c.EnableAIParsing = false
				c.MinBookSizeBytes = 0
			})
			path := f.loose[0]
			opt := func(s string) *string {
				if s == "" {
					return nil
				}
				return &s
			}
			b, err := f.store.CreateBook(&database.Book{Title: "Defiant", FilePath: path,
				Narrator: opt(tc.narrator), Publisher: opt(tc.publisher), Language: opt(tc.language), ASIN: opt(tc.asin)})
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path}))

			_, err = saveBookToDatabase(t.Context(), &Book{FilePath: path, Format: ".mp3", Title: "Defiant",
				Narrator: "From File", Publisher: "File House", Language: "English", ASIN: "B07TZKT8WS"})
			require.NoError(t, err)

			got, err := f.store.GetBookByID(b.ID)
			require.NoError(t, err)
			val := func(p *string) string {
				if p == nil {
					return ""
				}
				return *p
			}
			require.Equal(t, tc.wantNarrator, val(got.Narrator))
			require.Equal(t, tc.wantPublisher, val(got.Publisher))
			require.Equal(t, tc.wantLanguage, val(got.Language))
			require.Equal(t, tc.wantASIN, val(got.ASIN))
		})
	}
}

// An empty tag clears nothing, and a different one replaces nothing: the book
// was re-read because its file's size and time changed.
func TestRescan_EmptyOrDifferentTagsKeepTheBooksFields(t *testing.T) {
	for name, tags := range map[string]Book{
		"no tags": {},
		"other tags": {Title: "Other", Author: "Someone Else", Series: "Other Series", Position: 9, Year: 1999,
			Narrator: "Other Voice", Publisher: "Other House", Language: "French", ASIN: "B07TZKT8WS"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			config.SetForTest(func(c *config.Config) {
				c.EnableAIParsing = false
				c.MinBookSizeBytes = 0
			})
			path := f.loose[0]
			author, err := f.store.CreateAuthor("Pat Writer")
			require.NoError(t, err)
			series, err := f.store.CreateSeries("Long Series", &author.ID)
			require.NoError(t, err)
			b, err := f.store.CreateBook(&database.Book{Title: "Defiant", FilePath: path, AuthorID: &author.ID,
				SeriesID: &series.ID, SeriesSequence: new(4), Narrator: new("Suzy Jackson"), Description: new("About it."),
				Genre: new("Fantasy"), PrintYear: new(2020), AudiobookReleaseYear: new(2021),
				Publisher: new("GraphicAudio"), Language: new("German"), ASIN: new("B09S7HHR81")})
			require.NoError(t, err)
			require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path}))
			before, err := f.store.GetBookByID(b.ID)
			require.NoError(t, err)

			tags.FilePath, tags.Format = path, ".mp3"
			_, err = saveBookToDatabase(t.Context(), &tags)
			require.NoError(t, err)

			got, err := f.store.GetBookByID(b.ID)
			require.NoError(t, err)
			require.Equal(t, before.Title, got.Title)
			require.Equal(t, before.AuthorID, got.AuthorID)
			require.Equal(t, before.SeriesID, got.SeriesID)
			require.Equal(t, before.SeriesSequence, got.SeriesSequence)
			require.Equal(t, before.Narrator, got.Narrator)
			require.Equal(t, before.Description, got.Description)
			require.Equal(t, before.Genre, got.Genre)
			require.Equal(t, before.PrintYear, got.PrintYear)
			require.Equal(t, before.AudiobookReleaseYear, got.AudiobookReleaseYear)
			require.Equal(t, before.Publisher, got.Publisher)
			require.Equal(t, before.Language, got.Language)
			require.Equal(t, before.ASIN, got.ASIN)
		})
	}
}
