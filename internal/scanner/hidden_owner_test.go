// file: internal/scanner/hidden_owner_test.go
// guid: 21ac9e20-2df9-4c19-9aab-bf78ffe3e935

package scanner

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// New files beside a hidden version's go to it, unless a listed book is stored
// at their path: then they stay without a record.
func TestStagedArrival_HiddenVersionBehindAListedBook(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at is where the listed book is stored; "" for none.
		at    func(f ownershipFixture) string
		grows bool
	}{
		{"alone", nil, true},
		{"listed book at the first file", func(f ownershipFixture) string { return f.chapters[0] }, false},
		{"listed book at a new file", func(f ownershipFixture) string { return f.loose[0] }, false},
		{"listed book at the folder", func(f ownershipFixture) string { return f.dir }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			config.SetForTest(func(c *config.Config) {
				c.EnableAIParsing = false
				c.MinBookSizeBytes = 0
			})
			// The path lookup prefers a listed book only once this index is built.
			_, err := f.store.BackfillBookAtPathIndex(t.Context(), nil)
			require.NoError(t, err)
			_, err = f.store.ModifyBook(f.parent.ID, func(b *database.Book) error {
				hidden := false
				b.IsPrimaryVersion = &hidden
				b.FilePath = f.chapters[0]
				return nil
			})
			require.NoError(t, err)
			var listed *database.Book
			if tc.at != nil {
				listed, err = f.store.CreateBook(&database.Book{Title: "Listed", FilePath: tc.at(f)})
				require.NoError(t, err)
			}

			all := append(slices.Clone(f.chapters), f.loose...)
			require.NoError(t, ProcessBooksParallel(t.Context(), []Book{{FilePath: f.chapters[0], SegmentFiles: all, Format: ".mp3",
				Title: "Eldest", Author: "Christopher Paolini"}}, 1, nil, logger.New("test")))

			rows, err := f.store.GetBookFiles(f.parent.ID)
			require.NoError(t, err)
			want := len(f.chapters)
			if tc.grows {
				want = len(all)
			}
			require.Len(t, rows, want)
			ids, err := f.store.ListBookIDs()
			require.NoError(t, err)
			want = 1
			if listed != nil {
				want = 2
			}
			require.Len(t, ids, want, "the scan added a book")
			if listed != nil {
				rows, err = f.store.GetBookFiles(listed.ID)
				require.NoError(t, err)
				require.Empty(t, rows)
			}
		})
	}
}
