// file: internal/scanner/still_arriving_test.go
// guid: b2bc4e99-7579-4305-bed9-43a4910c81ec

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

// The files of a test are always new, so the check is off unless a test asks.
func init() { arrivalQuiet = 0 }

func TestStillArriving(t *testing.T) {
	t.Cleanup(SetArrivalQuietForTesting(time.Hour))
	dir := t.TempDir()
	path := filepath.Join(dir, "Hush.m4b")
	require.NoError(t, os.WriteFile(path, []byte("half"), 0o600))
	now := time.Now()
	check := func(ctx context.Context, at time.Time) (time.Time, bool) {
		return stillArriving(ctx, []string{dir}, at)
	}

	until, arriving := check(t.Context(), now)
	require.True(t, arriving)
	require.WithinDuration(t, now.Add(time.Hour), until, time.Minute)

	// A copy that carries the old modification time over is as new.
	old := now.AddDate(-2, 0, 0)
	require.NoError(t, os.Chtimes(path, old, old))
	_, arriving = check(t.Context(), now)
	require.True(t, arriving, "the change time says so")
	_, arriving = check(t.Context(), now.Add(time.Hour+time.Minute))
	require.False(t, arriving)

	// A bad clock (year 3870) holds nothing for ever.
	future := time.Date(3870, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, future, future))
	_, arriving = check(t.Context(), now.Add(time.Hour+time.Minute))
	require.False(t, arriving)

	// A file the app has is touched by its own tag writes.
	known := context.WithValue(t.Context(), runScanCacheKey{}, map[string]database.ScanCacheEntry{path: {}})
	_, arriving = check(known, now)
	require.False(t, arriving)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cover.jpg"), []byte("x"), 0o600))
	_, arriving = check(known, now)
	require.False(t, arriving, "only audio counts")
}

// A folder with a file still being copied is left whole, stays in the queue
// without a failed attempt, and is read once its files are quiet.
func TestProcessPending_WaitsForFilesStillArriving(t *testing.T) {
	t.Cleanup(SetArrivalQuietForTesting(time.Hour))
	li := newLayoutImport(t)
	const book = "Mara Quill/The Copper Tide"
	li.add(disc(book, 1, nil)...)
	db := li.store
	folder := filepath.Join(li.root, book)
	entries, err := os.ReadDir(folder)
	require.NoError(t, err)
	row := database.ScanPending{Folder: folder, Root: li.root}
	old := time.Now().AddDate(-1, 0, 0).Truncate(time.Second)
	for _, e := range entries {
		p := filepath.Join(folder, e.Name())
		require.NoError(t, os.Chtimes(p, old, old))
		row.Files = append(row.Files, database.ScanPendingFile{Path: p, Size: layoutFileSize, Mtime: old.Unix(), Reason: "new"})
	}
	require.NoError(t, db.UpsertScanPending(t.Context(), row))
	id := database.ScanPendingID(folder)
	drain := func() *PendingProgress {
		state := new(PendingProgress)
		require.NoError(t, DrainPending(t.Context(), db, "run", []string{id}, state, func(string) error { return nil }, func(b PendingBatch) error {
			return NewScanService(li.store).ProcessPending(t.Context(), &ScanRequest{}, nil, b)
		}))
		return state
	}
	state := drain()
	require.Equal(t, 1, state.Arriving)
	require.Equal(t, 1, state.Deferred)
	require.Zero(t, state.Failed)
	require.Empty(t, li.books())
	left, err := db.GetScanPending(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, left)
	require.Equal(t, "pending", left.State)
	require.Zero(t, left.Attempts)
	require.WithinDuration(t, time.Now().Add(time.Hour), left.NotBefore, time.Minute)

	SetArrivalQuietForTesting(time.Millisecond)
	state = drain()
	require.Equal(t, 1, state.Done)
	require.Zero(t, state.Arriving)
	require.Len(t, li.books(), 1)
	left, err = db.GetScanPending(t.Context(), id)
	require.NoError(t, err)
	require.Nil(t, left)
}
