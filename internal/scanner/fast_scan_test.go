// file: internal/scanner/fast_scan_test.go
// guid: e71ba57a-f26d-48f9-9c3d-68d00d6647fa

package scanner

import (
	"context"
	"fmt"
	"io/fs"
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
	start := time.Now()
	files, err := walkFastRoot(t.Context(), root, config.Snapshot().SupportedExtensions, nil, false, func(string) bool { return false },
		func(string, fs.DirEntry) bool { return false }, logger.New("test"))
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Len(t, files, 20000)
	t.Logf("20k walk %s", elapsed)
	require.Less(t, elapsed, 2*time.Second)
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
	require.Zero(t, ss.SkippedDirtyFolders())
}
