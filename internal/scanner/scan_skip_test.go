// file: internal/scanner/scan_skip_test.go
// guid: 27140783-e4af-41ce-8569-6e2d44479d8a

package scanner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// A file taken off a book on purpose must not reach the ownership check, which
// appends a file without a row to the folder's book as a late arrival. Its
// neighbour, which really is new, still does.
func TestScanLeavesFileTakenOffItsBook(t *testing.T) {
	for name, tc := range map[string]struct {
		size int64
		want bool // new-1.mp3 is scanned
	}{
		"same file":                {1, false},
		"another file at its path": {2, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwnershipFixture(t)
			useScannerStore(t, f.store)
			require.NoError(t, f.store.AddScanSkips([]database.ScanSkip{{Path: f.loose[0], Size: tc.size}}))

			books, err := ScanDirectoryParallel(t.Context(), f.dir, 1, logger.New("test"))
			require.NoError(t, err)
			got := map[string]bool{}
			for _, b := range books {
				files, err := scannedFilesOf(&b)
				require.NoError(t, err)
				for _, p := range files {
					got[filepath.Base(p)] = true
				}
			}
			require.Equal(t, tc.want, got["new-1.mp3"], "scanned: %v", got)
			require.True(t, got["new-2.mp3"], "scanned: %v", got)

			// The folder listing a book falls back to leaves it out too.
			listed, err := scannedFilesOf(&Book{FilePath: f.dir})
			require.NoError(t, err)
			require.Equal(t, tc.want, len(listed) == 5, "listed: %v", listed)
		})
	}
}

type skipFixture struct {
	*fastFixture
	path string
	err  error
}

func (f skipFixture) GetScanSkip(path string) (*database.ScanSkip, error) {
	if f.err != nil {
		return nil, f.err
	}
	if path != f.path {
		return nil, nil
	}
	return &database.ScanSkip{Path: path, Size: 3}, nil
}

func TestFastScanLeavesFileTakenOffItsBook(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	root := t.TempDir()
	off, keep := filepath.Join(root, "off.mp3"), filepath.Join(root, "keep.mp3")
	require.NoError(t, os.WriteFile(off, []byte("abc"), 0o600))
	require.NoError(t, os.WriteFile(keep, []byte("abc"), 0o600))

	run := func(fx skipFixture) FastScanResult {
		svc := &ScanService{db: fx}
		got, err := svc.PerformFastScan(t.Context(), &ScanRequest{FolderPath: &root}, logger.New("test"))
		require.NoError(t, err)
		return got
	}
	// The cache still knows the file from when it was on the book.
	fx := skipFixture{fastFixture: &fastFixture{cache: map[string]database.ScanCacheEntry{off: {Size: 3}}}, path: off}
	r := run(fx)
	require.Equal(t, 1, r.TotalOnDisk)
	require.Zero(t, r.Missing)
	require.Len(t, fx.rows, 1)
	require.Len(t, fx.rows[0].Files, 1)
	require.Equal(t, keep, fx.rows[0].Files[0].Path)

	// A list that cannot be read adds nothing this time.
	fx = skipFixture{fastFixture: &fastFixture{}, err: errors.New("closed")}
	require.Zero(t, run(fx).New)
}
