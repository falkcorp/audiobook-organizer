// file: internal/scanner/partial_downloads_degraded_test.go
// version: 1.0.0
// guid: 0b86e3f4-92d1-4a7c-8e05-c41a7f9d3b68
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With Deluge unreachable nothing says which files belong to a download, so the
// walk holds back audio files written within the quiet window (a download in
// flight keeps writing) and still reads the ones that have been quiet. Files
// only: a folder's own mtime says nothing about the files inside it.
func TestScanDirectoryParallel_DelugeDownHoldsBackRecentlyWrittenFiles(t *testing.T) {
	l := newUnfinishedLayout(t)
	ageAll(t, l.root)
	fresh := filepath.Join(l.unfinished, "03.mp3")
	require.NoError(t, os.WriteFile(fresh, []byte("audio"), 0o644)) // mtime = now
	installUnfinished(t, func(context.Context) ([]string, error) { return nil, errors.New("deluge: connection refused") })

	rec := newLevelRecorder()
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
	require.NoError(t, err)
	got := walked(books)

	assert.NotContains(t, got, fresh, "a file written moments ago may be a download in flight: %v", got)
	assert.Contains(t, got, filepath.Join(l.unfinished, "01.mp3"), "a quiet file is still read (fail open): %v", got)
	assert.Contains(t, got, l.soloUnfin, got)
	require.True(t, anyContains(rec.warnLines(), "Held back 1 audio file(s) modified in the last"), rec.warnLines())
	assert.True(t, anyContains(rec.warnLines(), "03.mp3"), "the summary names a sample: %v", rec.warnLines())
}

// The quiet window belongs to the degraded case only. A working Deluge answers
// the question exactly, and no Deluge configured is a configuration: neither
// may hold back a freshly written file.
func TestScanDirectoryParallel_QuietWindowOnlyAppliesWhenDelugeIsDown(t *testing.T) {
	t.Run("deluge answers", func(t *testing.T) {
		l := newUnfinishedLayout(t) // every file is fresh
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{l.unfinished}, nil })
		books, err := ScanDirectoryParallel(context.Background(), l.root, 2, newLevelRecorder())
		require.NoError(t, err)
		assert.True(t, under(walked(books), l.finished), "a fresh file of a finished torrent is scanned")
	})
	t.Run("no deluge configured", func(t *testing.T) {
		l := newUnfinishedLayout(t)
		SetUnfinishedDownloadsSource(nil)
		rec := newLevelRecorder()
		books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
		require.NoError(t, err)
		assert.True(t, under(walked(books), l.unfinished))
		assert.False(t, anyContains(rec.warnLines(), "Held back"), rec.warnLines())
	})
}

func TestHoldRecent_Boundaries(t *testing.T) {
	dir := evalBase(t)
	set := func(name string, age time.Duration) os.DirEntry {
		p := touch(t, dir, name)
		mt := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(p, mt, mt))
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.Name() == name {
				return e
			}
		}
		t.Fatalf("no entry %s", name)
		return nil
	}
	down := &scanDeferrals{fetchFailed: true}
	up := &scanDeferrals{}

	assert.True(t, down.holdRecent(set("recent.mp3", time.Minute)))
	assert.False(t, down.holdRecent(set("old.mp3", degradedQuietWindow+time.Minute)), "past the window is read")
	assert.False(t, down.holdRecent(set("future.mp3", -time.Hour)), "a future mtime (clock skew) must not wedge a file forever")
	assert.False(t, up.holdRecent(set("recent2.mp3", time.Minute)), "never with a working or absent client")
	var nilD *scanDeferrals
	assert.False(t, nilD.holdRecent(set("recent3.mp3", time.Minute)))
}
