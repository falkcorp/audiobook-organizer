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
