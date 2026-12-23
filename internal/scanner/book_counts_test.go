// file: internal/scanner/book_counts_test.go
// guid: d4a91f62-0c3e-4b7a-9f15-6e2b8a40c7d9

package scanner

import (
	"context"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/require"
)

// OnBookCounts tells a new book from a re-saved one: the scan-process run
// summary reports how many of the saved books are new.
func TestPerformScan_BookCountsSeparateNewFromSaved(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	t.Cleanup(func() { SetStore(nil) })

	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	folder := t.TempDir()
	writeReadableSegments(t, folder, "Batman Year One.mp3")
	ss := NewScanService(store)
	scan := func() (saved, created int) {
		force := true
		require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
			FolderPath:   &folder,
			ForceUpdate:  &force,
			OnBookCounts: func(_, s, c int) { saved, created = s, c },
		}, newLevelRecorder()))
		return saved, created
	}

	saved, created := scan()
	require.Equal(t, 1, saved, "first scan")
	require.Equal(t, 1, created, "first scan")

	saved, created = scan()
	require.Equal(t, 1, saved, "rescan")
	require.Equal(t, 0, created, "a rescan of a known file creates nothing")
}
