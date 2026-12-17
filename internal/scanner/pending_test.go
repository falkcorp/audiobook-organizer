// file: internal/scanner/pending_test.go
// guid: 81f04017-28d3-4b8a-97d3-f1f4bce62c74

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func TestPendingStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chapter.m4b")
	require.NoError(t, os.WriteFile(path, []byte("book"), 0600))
	now := time.Now()
	old := now.AddDate(-2, 0, 0).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, old, old))
	row := database.ScanPending{LastSeen: now, Files: []database.ScanPendingFile{{Path: path, Size: 4, Mtime: old.Unix()}}}
	check := func(want bool) {
		t.Helper()
		got, err := pendingStable(context.Background(), row, now)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := pendingStable(ctx, row, now)
	require.ErrorIs(t, err, context.Canceled)
	row.Files[0].Size++
	check(false)
	row.Files[0].Size--
	newer := old.Add(time.Second)
	require.NoError(t, os.Chtimes(path, newer, newer))
	check(false)
	row.Files[0].Mtime = newer.Unix()
	row.LastSeen = old
	check(false)
	require.NoError(t, os.Remove(path))
	check(false)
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
