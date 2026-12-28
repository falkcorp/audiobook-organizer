// file: internal/scanner/whole_book_totals_test.go
// guid: b248ea8d-6d15-4016-b19d-6dd740e16b40

package scanner

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A rescan keeps the size and length of the file a book holds: not those of
// another file its path names, and not the tag reader's estimate over a
// measured length. A length nobody measured is still taken from the scan.
func TestRescan_KeepsTotalsOfTheBooksOwnFile(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		otherPath                     bool
		bookSeconds, rowSeconds, want int
	}{
		{"the path names another file", true, 36983, 36983, 36983},
		{"measured length", false, 21455, 21455, 21455},
		{"length differs from the file's", false, 50000, 21455, 21900},
		{"no length yet", false, 0, 0, 21900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			config.SetForTest(func(c *config.Config) {
				c.EnableAIParsing = false
				c.MinBookSizeBytes = 0
			})
			path, own := f.loose[0], f.loose[0]
			if tc.otherPath {
				own = f.loose[1]
			}
			size := int64(587101943)
			book := &database.Book{Title: "Star Runner", FilePath: path, FileSize: &size}
			b, err := f.store.CreateBook(book)
			require.NoError(t, err)
			row := &database.BookFile{BookID: b.ID, FilePath: own, FileSize: size}
			if tc.rowSeconds > 0 {
				row.Duration = &tc.rowSeconds
			}
			require.NoError(t, f.store.CreateBookFile(row))
			// Creating the row totals the book, so its own length is set after.
			if tc.bookSeconds > 0 {
				_, err = f.store.ModifyBook(b.ID, func(cur *database.Book) error {
					cur.Duration = &tc.bookSeconds
					return nil
				})
				require.NoError(t, err)
			}

			_, err = saveBookToDatabase(t.Context(), &Book{FilePath: path, Format: ".mp3", Title: "Star Runner", Duration: 21900})
			require.NoError(t, err)

			got, err := f.store.GetBookByID(b.ID)
			require.NoError(t, err)
			require.NotNil(t, got.Duration)
			require.Equal(t, tc.want, *got.Duration)
			if !tc.otherPath {
				info, err := os.Stat(path)
				require.NoError(t, err)
				size = info.Size() // the file's own size is read, not estimated
			}
			require.Equal(t, size, *got.FileSize)
		})
	}
}
