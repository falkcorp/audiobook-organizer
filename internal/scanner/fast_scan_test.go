// file: internal/scanner/fast_scan_test.go
// guid: e71ba57a-f26d-48f9-9c3d-68d00d6647fa

package scanner

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// No catalog methods are supplied. An accidental book write fails the test.
type fastFixture struct {
	scanServiceStore
	database.ScanPendingStore
	dirty []string
	cache map[string]database.ScanCacheEntry
	rows  []database.ScanPending
}

func (f *fastFixture) GetScanCacheMapContext(context.Context) (map[string]database.ScanCacheEntry, error) {
	return f.cache, nil
}
func (f *fastFixture) GetDirtyBookFoldersContext(context.Context) ([]string, error) {
	return f.dirty, nil
}
func (f *fastFixture) UpsertScanPending(_ context.Context, row database.ScanPending) error {
	f.rows = append(f.rows, row)
	return nil
}

func TestFastScan(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	root := t.TempDir()
	f := &fastFixture{cache: map[string]database.ScanCacheEntry{}}
	svc := NewScanService(f)
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, name := range []string{"new", "changed", "dirty", "same", "missing"} {
		path := filepath.Join(root, name+".mp3")
		if name != "missing" {
			require.NoError(t, os.WriteFile(path, []byte("a"), 0600))
			require.NoError(t, os.Chtimes(path, stamp, stamp))
		}
		if name != "new" {
			size := int64(1)
			if name == "changed" {
				size++
			}
			f.cache[path] = database.ScanCacheEntry{Size: size, Mtime: stamp.Unix(), NeedsRescan: name == "dirty"}
		}
	}
	run := func(full bool) FastScanResult {
		f.rows = nil
		got, err := svc.PerformFastScan(t.Context(), &ScanRequest{FolderPath: &root, ForceUpdate: &full}, logger.New("test"))
		require.NoError(t, err)
		return got
	}
	r := run(false)
	require.Equal(t, FastScanResult{TotalOnDisk: 4, KnownUnchanged: 1, New: 1, Changed: 1, Dirty: 1, Leftover: 3, Missing: 1, PendingFolders: 1, IDs: []string{database.ScanPendingID(root)}}, r)
	require.Len(t, f.rows, 1)
	require.Len(t, f.rows[0].Files, 3)
	require.Equal(t, 4, run(true).Changed)
	root = t.TempDir()
	f.cache[filepath.Join(root, "gone.mp3")] = database.ScanCacheEntry{}
	r = run(false)
	require.Equal(t, []string{root}, r.RootUnreadable)
	require.Zero(t, r.Missing)
	require.Empty(t, f.rows)
	root = filepath.Join(root, "unmounted")
	require.Equal(t, []string{root}, run(false).RootUnreadable)
}

// A tag write or conversion that was cut off leaves its copy beside the book,
// with an audio extension. It is no new book and no part of the book beside it.
func TestScanLeavesOutUnfinishedCopies(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3", ".m4b"} })
	root := t.TempDir()
	stamp := time.Now().Add(-time.Hour)
	book := filepath.Join(root, "book.mp3")
	for _, path := range []string{book, filepath.Join(root, ".writetmp-3401.mp3"), filepath.Join(root, "id-run-transcode.tmp.m4b")} {
		require.NoError(t, os.WriteFile(path, []byte("a"), 0600))
		require.NoError(t, os.Chtimes(path, stamp, stamp))
	}

	f := &fastFixture{cache: map[string]database.ScanCacheEntry{}}
	full := false
	got, err := NewScanService(f).PerformFastScan(t.Context(), &ScanRequest{FolderPath: &root, ForceUpdate: &full}, logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalOnDisk)
	require.Len(t, f.rows, 1)
	require.Len(t, f.rows[0].Files, 1)
	require.Equal(t, book, f.rows[0].Files[0].Path)

	require.Equal(t, []string{book}, listAudioFilesInDir(root, config.AppConfig.SupportedExtensions))
	books, err := ScanDirectory(t.Context(), root, nil)
	require.NoError(t, err)
	require.Len(t, books, 1)
	require.Equal(t, book, books[0].FilePath)
	require.Empty(t, books[0].SegmentFiles)
}

func TestFastScanWalkLargeTree(t *testing.T) {
	if testing.Short() {
		t.Skip("synthetic tree")
	}
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	root := t.TempDir()
	for i := range 20 {
		dir := filepath.Join(root, fmt.Sprint(i))
		require.NoError(t, os.Mkdir(dir, 0700))
		for j := range 1000 {
			require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(j)+".mp3"), nil, 0600))
		}
	}
	// A wall-clock limit fails on a busy machine, so the walk is compared with one
	// that only lists and stats the same files, timed next to it. The best of a few
	// rounds is kept on each side.
	plain, fast := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for range 5 {
		start := time.Now()
		seen := map[string]int64{}
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err == nil {
				seen[path] = info.Size()
			}
			return err
		}))
		plain = min(plain, time.Since(start))
		require.Len(t, seen, 20000)

		start = time.Now()
		files, err := walkFastRoot(t.Context(), root, config.Snapshot().SupportedExtensions, nil, false, false, func(string) bool { return false },
			func(string, fs.DirEntry) bool { return false }, logger.New("test"))
		fast = min(fast, time.Since(start))
		require.NoError(t, err)
		require.Len(t, files, 20000)
	}
	t.Logf("20k walk %s, plain walk %s", fast, plain)
	require.Less(t, fast, 4*plain)
}

func TestFastScanEmptyDirtyFolderIsNotAnUnreadableRoot(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	dir := mkdir(t, f.libraryRoot, "Empty")
	ss.db = &fastFixture{
		dirty: []string{dir},
		cache: map[string]database.ScanCacheEntry{filepath.Join(dir, "gone.mp3"): {NeedsRescan: true}},
	}
	result, err := ss.PerformFastScan(t.Context(), &ScanRequest{}, newInfoRecorder())
	require.NoError(t, err)
	require.Empty(t, result.RootUnreadable)
	require.Zero(t, result.Missing)
	require.Equal(t, int64(1), ss.SkippedDirtyFolders())

	// The same directory requested explicitly still has root safeguards.
	result, err = ss.PerformFastScan(t.Context(), &ScanRequest{FolderPath: &dir}, newInfoRecorder())
	require.NoError(t, err)
	require.Equal(t, []string{dir}, result.RootUnreadable)
	// It looks at no flagged folders, so the library scan's count stays.
	require.Equal(t, int64(1), ss.SkippedDirtyFolders())
}
