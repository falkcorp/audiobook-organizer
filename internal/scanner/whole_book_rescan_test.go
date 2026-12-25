// file: internal/scanner/whole_book_rescan_test.go
// guid: 6b0f5e52-8f5e-4c39-9f0b-2f6d8c1a7e43

package scanner

import (
	"os"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// TestRescan_MultiFileBookKeepsItsFolderAndTotals: a rescan of a book of
// several files, because one of them changed or the scan is forced, keeps the
// folder the row is stored under and the whole book's size. It used to take
// the path and size of the first file.
func TestRescan_MultiFileBookKeepsItsFolderAndTotals(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	t.Cleanup(func() { SetStore(nil) })
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	dir := mkdir(t, t.TempDir(), "Batman Year One")
	files := writeReadableSegments(t, dir, "Batman Year One 01.mp3", "Batman Year One 02.mp3", "Batman Year One 03.mp3")
	grow := func(path string, n int) {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(data, make([]byte, n)...), 0o600))
	}
	for i, f := range files { // three different recordings
		grow(f, 100*(i+1))
	}
	total := func() (n int64) {
		for _, f := range files {
			info, err := os.Stat(f)
			require.NoError(t, err)
			n += info.Size()
		}
		return n
	}
	ss := NewScanService(store)
	scan := func(force bool) *database.Book {
		require.NoError(t, ss.PerformScan(t.Context(), &ScanRequest{FolderPath: &dir, ForceUpdate: &force}, logger.New("test")))
		books, err := store.GetAllBooksCore(10, 0)
		require.NoError(t, err)
		require.Len(t, books, 1)
		row, err := store.GetBookByID(books[0].ID)
		require.NoError(t, err)
		require.NotNil(t, row.FileSize)
		return row
	}
	first := scan(false)
	require.Equal(t, dir, first.FilePath)
	require.Equal(t, total(), *first.FileSize)

	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(files[1], later, later))
	for name, rescan := range map[string]bool{"one file changed": false, "forced": true} {
		row := scan(rescan)
		require.Equal(t, dir, row.FilePath, name)
		require.Equal(t, total(), *row.FileSize, name)
		require.Equal(t, first.Duration, row.Duration, name)
	}

	// A file replaced by a longer one still updates the total.
	grow(files[2], 5000)
	row := scan(false)
	require.Equal(t, dir, row.FilePath)
	require.Equal(t, total(), *row.FileSize)
}
