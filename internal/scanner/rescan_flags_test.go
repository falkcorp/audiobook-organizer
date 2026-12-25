// file: internal/scanner/rescan_flags_test.go
// guid: 91e6b7d2-0c3f-4d58-8b1a-f4a29c07e36d

package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// The flag of a book of several files goes when a library walk found every file
// as it was last read, and stays while there is something left to read. A forced
// rescan queues all its files although none changed.
func TestFastScan_RescanFlagOfSeveralFiles(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: root, Enabled: true})

	stamp := time.Now().Add(-1000 * time.Hour).Truncate(time.Second)
	book := func(title string) (string, []string) {
		dir := mkdir(t, root, title)
		b, err := st.CreateBook(&database.Book{Title: title, FilePath: dir})
		require.NoError(t, err)
		var files []string
		for _, name := range []string{"1.mp3", "2.mp3"} {
			path := filepath.Join(dir, name)
			require.NoError(t, os.WriteFile(path, []byte(title), 0o600))
			require.NoError(t, os.Chtimes(path, stamp, stamp))
			require.NoError(t, st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, FileSize: int64(len(title))}))
			ok, err := st.UpdateBookFileScanCache(path, stamp.Unix(), int64(len(title)))
			require.NoError(t, err)
			require.True(t, ok)
			files = append(files, path)
		}
		return b.ID, files
	}
	same, _ := book("Hush")
	changed, changedFiles := book("Year One")
	missing, missingFiles := book("Knightfall")
	forced, _ := book("The Cult")
	require.NoError(t, os.Chtimes(changedFiles[1], stamp, stamp.Add(time.Hour)))
	require.NoError(t, os.Remove(missingFiles[1]))
	for _, id := range []string{same, changed, missing} {
		require.NoError(t, st.MarkNeedsRescan(id))
	}
	require.NoError(t, st.ForceBookRescan(forced))

	ss := NewScanService(st)
	ss.cfg = config.Fixed(&config.Config{SupportedExtensions: []string{".mp3"}})
	got, err := ss.PerformFastScan(t.Context(), &ScanRequest{}, logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, 2, got.Dirty, "both files of the forced book are read again")
	require.Equal(t, 1, got.Changed)

	flagged := func(id string) bool {
		b, err := st.GetBookByID(id)
		require.NoError(t, err)
		return b.NeedsRescan != nil && *b.NeedsRescan
	}
	require.False(t, flagged(same), "nothing is left to read")
	require.True(t, flagged(changed))
	require.True(t, flagged(missing))
	require.True(t, flagged(forced))
}

// A flag set again after the scan listed the books belongs to a later change.
func TestClearRescanFlag_KeepsAFlagSetDuringTheScan(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	b, err := st.CreateBook(&database.Book{Title: "Hush", FilePath: "/library/Hush"})
	require.NoError(t, err)
	require.NoError(t, st.MarkNeedsRescan(b.ID))
	list := func() database.FlaggedBook {
		books, err := st.GetFlaggedBooks(t.Context())
		require.NoError(t, err)
		require.Len(t, books, 1)
		return books[0]
	}
	before := list()
	require.NoError(t, st.MarkNeedsRescan(b.ID))
	cleared, err := st.ClearRescanFlagIfUntouched(before)
	require.NoError(t, err)
	require.False(t, cleared)
	cleared, err = st.ClearRescanFlagIfUntouched(list())
	require.NoError(t, err)
	require.True(t, cleared)
	books, err := st.GetFlaggedBooks(t.Context())
	require.NoError(t, err)
	require.Empty(t, books)
}
