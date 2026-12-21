// file: internal/scanner/segment_scan_cache_test.go
// guid: 03ab8abd-2450-47fd-99ef-401a6ac9374e

package scanner

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// A multi-file book's segments get a scan-cache stamp once the scan has
// processed them, so the next discovery pass sees them as unchanged instead of
// "new" and does not queue the folder again (prod 2026-12-20: one incremental
// scan re-queued ~298k unchanged files this way).
func TestScanStampsEverySegmentOfAMultiFileBook(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	var paths []string
	for _, name := range []string{"01 Chapter One.mp3", "02 Chapter Two.mp3", "03 Chapter Three.mp3"} {
		paths = append(paths, f.write(t, name, "A Novel", "Press", old))
	}
	require.Zero(t, f.scan(t))
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1, "the three chapters are one book")

	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	for _, p := range paths {
		e, ok := cache[p]
		require.True(t, ok, "%s has no scan-cache entry", p)
		require.Equal(t, old.Unix(), e.Mtime)
		require.False(t, e.NeedsRescan)
		require.Empty(t, fastReason(cache, p, e.Size, old.Unix(), false), "an unchanged segment is not queued again")
	}
}

// A segment still inside the rescan-age window is left unstamped, so the next
// scan reads it again (it may still be being written); a settled one is
// stamped.
func TestSegmentStampLeavesAFreshFileUnstamped(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	settled := f.write(t, "01 Chapter One.mp3", "A Novel", "Press", old)
	fresh := f.write(t, "02 Chapter Two.mp3", "A Novel", "Press", old)
	require.Zero(t, f.scan(t))
	clear := func(p string) {
		rows, err := database.BookFileRowsAtPath(f.store, p)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		_, err = f.store.UpdateBookFileScanCache(p, 1, 1) // a stale stamp
		require.NoError(t, err)
	}
	clear(settled)
	clear(fresh)
	now := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(fresh, now, now))
	withRescanAge(t, 24)

	writeBackSegmentScanCache(f.dir, []string{settled, fresh}, logger.New("test"))

	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	require.Equal(t, old.Unix(), cache[settled].Mtime, "a settled segment is stamped")
	require.Equal(t, int64(1), cache[fresh].Mtime, "a fresh segment keeps its old stamp, so the next scan reads it again")
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.True(t, f.needsRescan(t, all[0].ID), "a fresh segment re-arms its book so the next scan walks the folder")
}

// The folder's own mtime is not a reason to re-arm a multi-file book: it moves
// on any rename or cover write in the folder (our own write-backs), and
// re-arming on it kept ~40.6k books flagged on prod (2026-12-20).
func TestScanDoesNotReArmAMultiFileBookForItsFolderDate(t *testing.T) {
	f := newSplitFolderFixture(t)
	withRescanAge(t, 24)
	old := time.Now().Add(-48 * time.Hour)
	f.write(t, "01 Chapter One.mp3", "A Novel", "Press", old)
	f.write(t, "02 Chapter Two.mp3", "A Novel", "Press", old)
	f.write(t, "03 Chapter Three.mp3", "A Novel", "Press", old)
	now := time.Now()
	require.NoError(t, os.Chtimes(f.dir, now, now)) // the folder was just touched
	require.Zero(t, f.scan(t))
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.False(t, f.needsRescan(t, all[0].ID))
}

// A two-file folder is grouped as a directory book (no segment list), which
// took a path with no scan-cache write-back at all: its files were never
// stamped and every scan queued the folder again (SCAN-STAMP-2FILE).
func TestScanStampsBothFilesOfATwoFileDirectoryBook(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	paths := []string{
		f.write(t, "Part A.mp3", "A Novel", "Press", old),
		f.write(t, "Part B.mp3", "A Novel", "Press", old),
	}
	require.Zero(t, f.scan(t))
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1, "the two files are one book")

	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	for _, p := range paths {
		e, ok := cache[p]
		require.True(t, ok, "%s has no scan-cache entry", p)
		require.Equal(t, old.Unix(), e.Mtime)
		require.False(t, e.NeedsRescan)
		require.Empty(t, fastReason(cache, p, e.Size, old.Unix(), false), "an unchanged file is not queued again")
	}
	require.False(t, f.needsRescan(t, all[0].ID))
}

// Stamping a row with the mtime and size it already holds reports success
// without changing it, and a flagged row is still cleared.
func TestUpdateBookFileScanCacheUnchangedIsANoOp(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	p := f.write(t, "01 Chapter One.mp3", "A Novel", "Press", old)
	f.write(t, "02 Chapter Two.mp3", "A Novel", "Press", old)
	f.write(t, "03 Chapter Three.mp3", "A Novel", "Press", old)
	require.Zero(t, f.scan(t))
	fi, err := os.Stat(p)
	require.NoError(t, err)

	ok, err := f.store.UpdateBookFileScanCache(p, fi.ModTime().Unix(), fi.Size())
	require.NoError(t, err)
	require.True(t, ok)
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	require.Equal(t, fi.Size(), cache[p].Size)

	ok, err = f.store.UpdateBookFileScanCache(p, fi.ModTime().Unix(), fi.Size()+1)
	require.NoError(t, err)
	require.True(t, ok)
	cache, err = f.store.GetScanCacheMap()
	require.NoError(t, err)
	require.Equal(t, fi.Size()+1, cache[p].Size, "a different size is written")
}

// A book of short chapters, each under MinBookSizeBytes but not together, is
// a real book: it was taken for a suspicious single file (its first segment),
// stamped as that one file, and its other segments were never stamped, so
// every scan queued the folder again (prod 2026-12-21, a 19-chapter book).
func TestScanJudgesASegmentBookBySizeOfAllSegments(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	var paths []string
	for _, name := range []string{"01 Chapter One.mp3", "02 Chapter Two.mp3", "03 Chapter Three.mp3"} {
		paths = append(paths, f.write(t, name, "A Novel", "Press", old))
	}
	var total int64
	for _, p := range paths {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		total += fi.Size()
	}
	config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = total - 1 })
	require.Zero(t, f.scan(t))
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	b, err := f.store.GetBookByID(all[0].ID)
	require.NoError(t, err)
	require.NotEqual(t, "suspicious", derefString(b.LibraryState), "the chapters together are over the threshold")

	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	for _, p := range paths {
		e, ok := cache[p]
		require.True(t, ok, "%s has no scan-cache entry", p)
		require.Equal(t, old.Unix(), e.Mtime)
	}
}

// A segment-list book that is small as a whole is still suspicious, and every
// segment that has a row is stamped, not just the first.
func TestSuspiciousSegmentBookStampsEverySegment(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := time.Now().Add(-48 * time.Hour)
	var paths []string
	for _, name := range []string{"01 Chapter One.mp3", "02 Chapter Two.mp3", "03 Chapter Three.mp3"} {
		paths = append(paths, f.write(t, name, "A Novel", "Press", old))
	}
	require.Zero(t, f.scan(t)) // rows for all three
	for _, p := range paths {
		_, err := f.store.UpdateBookFileScanCache(p, 1, 1) // stale stamps
		require.NoError(t, err)
	}
	config.SetForTest(func(c *config.Config) { c.MinBookSizeBytes = 1 << 30 })
	require.Zero(t, f.scan(t))
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	for _, p := range paths {
		require.Equal(t, old.Unix(), cache[p].Mtime, "%s was not stamped", p)
	}
}
