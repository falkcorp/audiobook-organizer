// file: internal/scanner/pending_test.go
// guid: 81f04017-28d3-4b8a-97d3-f1f4bce62c74

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/stretchr/testify/require"
)

func TestPendingReady(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chapter.m4b")
	require.NoError(t, os.WriteFile(path, []byte("book"), 0600))
	now := time.Now()
	old := now.AddDate(-2, 0, 0).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))
	row := database.ScanPending{LastSeen: now, Files: []database.ScanPendingFile{{Path: path, Size: 4, Mtime: old.Unix()}}}
	ready := func() {
		t.Helper()
		ok, d, err := pendingReady(context.Background(), row, now)
		require.NoError(t, err)
		require.Nil(t, d)
		require.True(t, ok)
	}
	parked := func(files int) {
		t.Helper()
		ok, d, err := pendingReady(context.Background(), row, now)
		require.NoError(t, err)
		require.False(t, ok)
		require.NotNil(t, d)
		require.Equal(t, now.Add(pendingSettle), d.Until)
		require.NotNil(t, d.Files)
		require.Len(t, d.Files, files)
	}
	ready()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := pendingReady(ctx, row, now)
	require.ErrorIs(t, err, context.Canceled)

	// A snapshot that differs from disk is parked with the disk's snapshot.
	row.Files[0].Size++
	parked(1)
	row.Files[0].Size--
	newer := old.Add(time.Second)
	require.NoError(t, os.Chtimes(path, newer, newer))
	parked(1)
	row.Files[0].Mtime = newer.Unix()
	ready()
	// Written after discovery: parked.
	row.LastSeen = old
	parked(1)
	row.LastSeen = now

	// Recently changed is NOT a reason to wait (the rescan-age gate is the
	// pipeline's, for cached files only): this jammed the queue on 2026-12-21.
	recent := now.Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, recent, recent))
	row.Files[0].Mtime = recent.Unix()
	ready()

	// A bad clock (year 3870) is never "after LastSeen".
	future := time.Date(3870, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, future, future))
	info, err := os.Stat(path) // the filesystem may clamp the year
	require.NoError(t, err)
	require.True(t, info.ModTime().After(now.Add(pendingFutureSlack)))
	row.Files[0].Mtime = info.ModTime().Unix()
	ready()

	// Every file gone: parked with an empty snapshot (the store deletes it).
	require.NoError(t, os.Remove(path))
	parked(0)
	row.Files = nil
	parked(0)
}

func TestPendingBatchDisposesEveryClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chapter.m4b")
	require.NoError(t, os.WriteFile(path, []byte("book"), 0600))
	old := time.Now().AddDate(-2, 0, 0).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))
	row := database.ScanPending{ID: "stable", Files: []database.ScanPendingFile{{Path: path, Size: 4, Mtime: old.Unix()}}}
	changed := database.ScanPending{ID: "changed", Files: []database.ScanPendingFile{{Path: path, Size: 3, Mtime: old.Unix()}}}
	results := map[string]bool{}
	batch := PendingBatch{Rows: []database.ScanPending{row, changed}, Finish: func(r database.ScanPending, done bool, cause error) error {
		results[r.ID] = done
		if _, ok := errors.AsType[*PendingDeferral](cause); ok {
			return nil
		}
		return cause
	}}
	err := batch.process(context.Background(), func(ctx context.Context, i int) (bool, error) {
		if i != 0 || ctx.Value(pendingDirectOnly{}) != true {
			return false, os.ErrInvalid
		}
		return true, nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"stable": true, "changed": false}, results)
}

func TestPendingQueueRecovery(t *testing.T) {
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	root, ctx := t.TempDir(), t.Context()
	var ids []string
	for _, name := range []string{"first", "second", "third"} {
		folder := filepath.Join(root, name)
		require.NoError(t, db.UpsertScanPending(ctx, database.ScanPending{Folder: folder, Root: root, Files: []database.ScanPendingFile{{Path: filepath.Join(folder, "chapter")}}}))
		ids = append(ids, database.ScanPendingID(folder))
	}
	first, err := PendingIDs(ctx, db, 2, nil)
	require.NoError(t, err)
	require.Equal(t, ids[:2], first)
	state := new(PendingProgress)
	save := func(string) error { return nil }
	err = DrainPending(ctx, db, "one", ids, state, save, func(batch PendingBatch) error {
		require.Len(t, batch.Rows, 3)
		require.NoError(t, batch.Finish(batch.Rows[0], true, nil))
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, state.Finished[ids[0]])
	require.NoError(t, DrainPending(ctx, db, "two", ids, state, save, func(batch PendingBatch) error {
		require.Len(t, batch.Rows, 2)
		require.NoError(t, DrainPending(ctx, db, "three", ids, new(PendingProgress), save, func(PendingBatch) error {
			t.Fatal("double claim")
			return nil
		}))
		for _, row := range batch.Rows {
			require.Zero(t, row.Attempts)
			require.NoError(t, batch.Finish(row, true, nil))
		}
		return nil
	}))
	require.Equal(t, 3, state.Done)
	require.Equal(t, 3, state.Files)
	require.Equal(t, 3, state.Total)
	remaining, err := PendingIDs(ctx, db, 0, nil)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestPendingChapterJoinsExistingBook(t *testing.T) {
	f := newSplitFolderFixture(t)
	now := time.Now().Add(-time.Hour)
	first := f.write(t, "01 Chapter One.mp3", "A Novel", "Press", now)
	second := f.write(t, "02 Chapter Two.mp3", "A Novel", "Press", now)
	owner := f.book(t, "A Novel", f.dir, first, second)
	added := f.write(t, "03 Chapter Three.mp3", "A Novel", "Press", now)
	info, err := os.Stat(added)
	require.NoError(t, err)
	row := database.ScanPending{Folder: f.dir, Root: f.dir, Files: []database.ScanPendingFile{{Path: added, Size: info.Size(), Mtime: info.ModTime().Unix()}}}
	var done bool
	err = NewScanService(f.store).ProcessPending(t.Context(), &ScanRequest{}, nil, PendingBatch{Rows: []database.ScanPending{row}, Finish: func(_ database.ScanPending, ok bool, err error) error { done = ok; return err }})
	require.NoError(t, err)
	require.True(t, done)
	books, owners := f.state(t)
	require.Len(t, books, 1)
	require.Equal(t, owner, owners[added])
}

func TestPendingMoveRelinksTaggedBook(t *testing.T) {
	f := newSplitFolderFixture(t)
	old := filepath.Join(t.TempDir(), "gone", "moved.mp3")
	id := f.book(t, "Moved", old)
	path := f.write(t, "moved.mp3", "Moved", "Press", time.Now())
	info, err := os.Stat(path)
	require.NoError(t, err)
	batch := PendingBatch{Rows: []database.ScanPending{{Folder: f.dir, Files: []database.ScanPendingFile{{Path: path, Size: info.Size(), Mtime: info.ModTime().Unix()}}}}, Finish: func(_ database.ScanPending, done bool, err error) error {
		if !done {
			return os.ErrInvalid
		}
		return err
	}}
	require.NoError(t, batch.process(t.Context(), func(ctx context.Context, i int) (bool, error) {
		book := &Book{Title: "Moved", FilePath: batch.Rows[i].Files[0].Path, Format: ".mp3", BookOrganizerID: id}
		_, err := saveBookToDatabase(ctx, book)
		return err == nil, err
	}))
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, id, all[0].ID)
	require.Equal(t, path, all[0].FilePath)
}

// A folder that is not ready is parked, not charged an attempt, and the next
// PendingIDs skips it, so it cannot sit at the head of the queue.
func TestPendingDeferralParksFolder(t *testing.T) {
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	root, ctx := t.TempDir(), t.Context()
	var ids []string
	for _, name := range []string{"first", "second", "third"} {
		folder := filepath.Join(root, name)
		require.NoError(t, db.UpsertScanPending(ctx, database.ScanPending{Folder: folder, Root: root, Files: []database.ScanPendingFile{{Path: filepath.Join(folder, "a"), Size: 1}}}))
		ids = append(ids, database.ScanPendingID(folder))
	}
	state := new(PendingProgress)
	save := func(string) error { return nil }
	fresh := []database.ScanPendingFile{{Path: filepath.Join(root, "second", "a"), Size: 7}}
	require.NoError(t, DrainPending(ctx, db, "one", ids, state, save, func(batch PendingBatch) error {
		require.NoError(t, batch.Finish(batch.Rows[0], false, &PendingDeferral{Until: time.Now().Add(time.Hour)}))
		require.NoError(t, batch.Finish(batch.Rows[1], false, &PendingDeferral{Until: time.Now().Add(time.Hour), Files: fresh}))
		require.NoError(t, batch.Finish(batch.Rows[2], false, &PendingDeferral{Until: time.Now().Add(time.Hour), Files: []database.ScanPendingFile{}}))
		return nil
	}))
	require.Equal(t, 3, state.Deferred)
	require.Zero(t, state.Failed)

	first, err := db.GetScanPending(ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, "pending", first.State)
	require.Zero(t, first.Attempts)
	require.True(t, first.NotBefore.After(time.Now()))
	second, err := db.GetScanPending(ctx, ids[1])
	require.NoError(t, err)
	require.Equal(t, fresh, second.Files)
	require.Equal(t, int64(7), second.TotalBytes)
	third, err := db.GetScanPending(ctx, ids[2])
	require.NoError(t, err)
	require.Nil(t, third, "a folder with nothing left to read is dropped")

	next, err := PendingIDs(ctx, db, 10, nil)
	require.NoError(t, err)
	require.Empty(t, next, "parked folders are skipped until NotBefore")

	// Rediscovery takes a new snapshot and clears the park.
	require.NoError(t, db.UpsertScanPending(ctx, database.ScanPending{Folder: filepath.Join(root, "first"), Root: root, Files: []database.ScanPendingFile{{Path: filepath.Join(root, "first", "a"), Size: 1}}}))
	next, err = PendingIDs(ctx, db, 10, nil)
	require.NoError(t, err)
	require.Equal(t, []string{ids[0]}, next)
}

func TestPendingScanCacheDirectPaths(t *testing.T) {
	root := t.TempDir()
	var folders, want, got []string
	for i := range 200 {
		folder := filepath.Join(root, fmt.Sprint(i))
		folders = append(folders, folder)
		want = append(want, writeFolder(t, folder, "new.mp3", "known.mp3")...)
	}
	writeFolder(t, filepath.Join(folders[0], "nested"), "other.mp3")
	writeFolder(t, root, "outside.mp3")
	require.NoError(t, os.Symlink(want[0], filepath.Join(folders[0], "link.mp3")))
	var mu sync.Mutex
	db := &database.MockStore{GetScanCacheEntriesFunc: func(_ context.Context, paths []string) (map[string]database.ScanCacheEntry, error) {
		mu.Lock()
		got = append(got, paths...)
		mu.Unlock()
		return nil, nil
	}}
	_, err := NewScanService(db).pendingScanCache(t.Context(), folders, logger.New("test"))
	require.NoError(t, err)
	require.ElementsMatch(t, want, got)
}

func TestPendingSkipsSiblingDuringLibraryScan(t *testing.T) {
	f := newSplitFolderFixture(t)
	now := time.Now().Add(-time.Hour)
	known := f.write(t, "First.mp3", "First", "Press", now)
	added := f.write(t, "Second.mp3", "Second", "Other", now)
	f.book(t, "First", known, known)
	f.book(t, "Second", added, added)
	info, err := os.Stat(known)
	require.NoError(t, err)
	ok, err := f.store.UpdateBookFileScanCache(known, info.ModTime().Unix(), info.Size())
	require.NoError(t, err)
	require.True(t, ok)
	info, err = os.Stat(added)
	require.NoError(t, err)
	row := database.ScanPending{Folder: f.dir, Root: f.dir, Files: []database.ScanPendingFile{{Path: added, Size: info.Size(), Mtime: info.ModTime().Unix()}}}
	library := map[string]database.ScanCacheEntry{"/other.mp3": {Mtime: 1}}
	release := AcquireScanCache(library)
	defer release()
	prev := processFileWork
	t.Cleanup(func() { processFileWork = prev })
	var knownReads, addedReads atomic.Int32
	processFileWork = func(ctx context.Context, path string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		if path == known {
			knownReads.Add(1)
		}
		if path == added {
			addedReads.Add(1)
		}
		return prev(ctx, path)
	}
	var during map[string]database.ScanCacheEntry
	var refs int
	err = NewScanService(f.store).ProcessPending(t.Context(), &ScanRequest{}, nil, PendingBatch{Rows: []database.ScanPending{row}, Finish: func(_ database.ScanPending, done bool, err error) error {
		globalScanCacheMu.RLock()
		during, refs = globalScanCache, scanCacheRefs
		globalScanCacheMu.RUnlock()
		return err
	}})
	require.NoError(t, err)
	require.Equal(t, 1, refs)
	require.Equal(t, library, during)
	require.Equal(t, library, peekGlobalScanCache())
	require.Zero(t, knownReads.Load())
	require.Positive(t, addedReads.Load())
}

// The background queue scans a quarter of concurrent_scans' folders at once.
func TestPendingFolderWorkers_QuarterOfTheScanWidth(t *testing.T) {
	old := config.AppConfig.ConcurrentScans
	t.Cleanup(func() { config.AppConfig.ConcurrentScans = old })
	for _, tc := range []struct{ scans, want int }{{48, 12}, {8, 2}, {3, 1}, {1, 1}, {0, 1}} {
		config.AppConfig.ConcurrentScans = tc.scans
		if got := pendingFolderWorkers(); got != tc.want {
			t.Errorf("concurrent_scans %d: got %d folders at once, want %d", tc.scans, got, tc.want)
		}
	}
}
