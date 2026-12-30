// file: internal/transcode/stored_duration_test.go
// guid: e355f173-9f2b-4577-9baa-87ddde9c304f

package transcode

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The progress total was a thousandth of the real length, so a transcode read as
// finished after its first few seconds.
func TestStoredDurationUs(t *testing.T) {
	file := func(sec int) database.BookFile {
		var f database.BookFile
		require.NoError(t, f.SetMeasuredDuration(sec))
		return f
	}
	hour := 3600
	book := &database.Book{Duration: &hour}

	require.Equal(t, int64(90_000_000), storedDurationUs(book, []database.BookFile{file(60), file(30)}))
	require.Equal(t, int64(3_600_000_000), storedDurationUs(book, []database.BookFile{{}}), "no file duration: the book's")
	require.Zero(t, storedDurationUs(&database.Book{}, nil))
}
