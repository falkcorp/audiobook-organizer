// file: internal/metafetch/writeback_stamp_test.go
// guid: 88753e98-8b53-4e82-bf27-889228d71ba0

package metafetch

import (
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func TestWriteBackAcknowledgesCompleteSnapshot(t *testing.T) {
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	book, err := db.CreateBook(&database.Book{Title: "Original"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name                                string
		written, matched, failed, protected int
		dirty                               bool
	}{
		{"written", 1, 0, 0, 0, false},
		{"matched", 0, 1, 0, 0, false},
		{"partial", 1, 0, 1, 0, true},
		{"protected", 0, 0, 0, 1, true},
		{"empty", 0, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited, e := db.ModifyBook(book.ID, func(row *database.Book) error {
				before := *row
				row.Title = tc.name
				database.MarkTagChanges(&before, row, false)
				return nil
			})
			require.NoError(t, e)
			require.NotNil(t, edited.MetadataUpdatedAt)
			require.NoError(t, acknowledgeTags(db, book.ID, book.ID, time.Now(), tc.written, tc.matched, tc.failed, tc.protected))
			got, e := db.GetBookByID(book.ID)
			require.NoError(t, e)
			require.Equal(t, tc.dirty, got.LastWrittenAt == nil || got.LastWrittenAt.Before(*got.MetadataUpdatedAt))
			require.True(t, got.UpdatedAt.Equal(*edited.UpdatedAt))
		})
	}
}
