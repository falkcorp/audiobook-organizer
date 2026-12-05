// file: internal/scanner/directory_book_held_files_test.go
// version: 1.0.0
// guid: 5e2a9c07-3b18-4d64-8f91-a7c0d3e6b215
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// A directory verdict claims a folder by FilePath, and the rows are then
// minted from the folder. The walk had already left a file of an unfinished
// torrent out of the list the verdict was reached from, but the row minting and
// the ownership check re-listed the folder with os.ReadDir, so the held file
// got a book_file row anyway: a half-downloaded file hashed, probed and owned
// by the book. The rows must come from the list the grouping claimed, and the
// next scan, with the torrent finished, must add the file.
func TestDirectoryBook_HeldFileGetsNoRowUntilItsTorrentFinishes(t *testing.T) {
	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	defer SetStore(nil)

	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	root := evalBase(t)
	dir := filepath.Join(root, "Batman Hush")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	// Unnumbered names, so only the directory verdict can claim them. The held
	// file sorts FIRST: it is the one a re-listing would pick as the book's
	// first file.
	names := []string{"Batman Hush Epilogue.mp3", "Batman Hush Prologue.mp3", "Batman Hush Riddler.mp3"}
	writeDirFixture(t, dir, names, "Batman Hush", func(int) bool { return true })
	held := filepath.Join(dir, names[0])

	rowPaths := func() []string {
		all, err := store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		require.Len(t, all, 1, "one folder, one book")
		rows, err := store.GetBookFiles(all[0].ID)
		require.NoError(t, err)
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.FilePath
		}
		return out
	}
	scanOnce := func() {
		books, err := ScanDirectoryParallel(context.Background(), root, 1, logger.New("test"))
		require.NoError(t, err)
		require.Len(t, books, 1)
		require.Equal(t, dir, books[0].FilePath, "the folder is a directory-verdict book")
		require.NoError(t, ProcessBooksParallel(context.Background(), books, 1, nil, logger.New("test")))
	}

	// Scan 1: the first file belongs to a torrent that is still downloading.
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{held}, nil })
	scanOnce()
	got := rowPaths()
	require.ElementsMatch(t, []string{filepath.Join(dir, names[1]), filepath.Join(dir, names[2])}, got,
		"the book owns the two finished files and not the one a torrent still holds")
	// The book's identity hash is taken from its first claimed file. A
	// re-listing of the folder would pick the held file (it sorts first) and
	// hash a file that is still downloading.
	wantHash, err := ComputeFileHash(filepath.Join(dir, names[1]))
	require.NoError(t, err)
	heldHash, err := ComputeFileHash(held)
	require.NoError(t, err)
	require.NotEqual(t, wantHash, heldHash, "fixture files must differ or the assertion proves nothing")
	all, err := store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.NotNil(t, all[0].FileHash)
	require.Equal(t, wantHash, *all[0].FileHash,
		"the book is hashed from its first claimed file, not from the held one")

	// Scan 2: the torrent finished. The file is new to the book and joins it.
	installUnfinished(t, func(context.Context) ([]string, error) { return nil, nil })
	scanOnce()
	require.ElementsMatch(t, []string{held, filepath.Join(dir, names[1]), filepath.Join(dir, names[2])}, rowPaths(),
		"the next scan after the torrent finished adds the held file to the same book")
}

// scannedFilesOf of a directory book answers with the files the grouping
// claimed even when the folder holds more.
func TestScannedFilesOf_DirectoryBookUsesItsClaimedFiles(t *testing.T) {
	dir := t.TempDir()
	names := []string{"Batman Hush Epilogue.mp3", "Batman Hush Prologue.mp3"}
	paths := writeDirFixture(t, dir, names, "Batman Hush", func(int) bool { return true })

	oldExts := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	got, err := scannedFilesOf(&Book{FilePath: dir})
	require.NoError(t, err)
	require.ElementsMatch(t, paths, got, "with no claimed list the folder is listed, as it always was")

	got, err = scannedFilesOf(&Book{FilePath: dir, directoryFiles: paths[1:]})
	require.NoError(t, err)
	require.Equal(t, paths[1:], got)
}
