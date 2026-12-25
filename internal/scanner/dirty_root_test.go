// file: internal/scanner/dirty_root_test.go
// guid: 7b2f9d05-3c6e-4e18-a1d4-58c0f3e9726b

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// A flagged book lying loose in the library root puts the root on the dirty
// list. Only the files directly in the root are walked, and a flagged folder
// below it is still walked on its own.
func TestDirtyLibraryRootIsNotWalkedWhole(t *testing.T) {
	f := newScopeFixture(t)
	f.apply(t)
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	root := libroot.Dir()
	require.NotEmpty(t, root)
	flagged := mkdir(t, root, "Knightfall")
	other := mkdir(t, root, "Year One")
	loose := filepath.Join(root, "Hush.mp3")
	inFlagged, inOther := filepath.Join(flagged, "1.mp3"), filepath.Join(other, "1.mp3")
	for _, path := range []string{loose, inFlagged, inOther} {
		require.NoError(t, os.WriteFile(path, []byte("audio"), 0o600))
	}

	db := &fastFixture{dirty: []string{root, flagged}, cache: map[string]database.ScanCacheEntry{
		filepath.Join(other, "gone.mp3"): {},
	}}
	ss := NewScanService(db)
	ss.cfg = config.Fixed(&config.Config{SupportedExtensions: []string{".mp3"}})
	got, err := ss.PerformFastScan(t.Context(), &ScanRequest{}, logger.New("test"))
	require.NoError(t, err)
	var queued []string
	for _, row := range db.rows {
		for _, file := range row.Files {
			queued = append(queued, file.Path)
		}
	}
	slices.Sort(queued)
	want := []string{loose, inFlagged}
	slices.Sort(want)
	require.Equal(t, want, queued)
	require.Zero(t, got.Missing, "a file below the root was not looked for, so it is not missing")

	origin := rootOrigin(nil, nil, false)
	folders := ss.mergeDirtyFolders(nil, []string{root, flagged, loose}, origin, logger.New("test"))
	require.Equal(t, []string{root, flagged}, folders, "a file is not a folder to walk")
	require.True(t, origin.walksDirectOnly(root))
	require.False(t, origin.walksDirectOnly(flagged))

	books, err := ScanDirectoryParallel(context.WithValue(t.Context(), pendingDirectOnly{}, true), root, 1, logger.New("test"))
	require.NoError(t, err)
	require.Len(t, books, 1)
	require.Equal(t, loose, books[0].FilePath)
}
