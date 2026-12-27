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
