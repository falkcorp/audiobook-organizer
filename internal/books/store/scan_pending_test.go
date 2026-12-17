// file: internal/books/store/scan_pending_test.go
// guid: 9483be1e-d16f-4252-8c44-27ecb4e241ec

package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanPending(t *testing.T) {
	s, ctx, root := newRawPebble(t), t.Context(), t.TempDir()
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		folder := filepath.Join(root, name)
		row := ScanPending{Folder: folder, Root: root, Files: []ScanPendingFile{{Path: filepath.Join(folder, "part"), Size: 12, Reason: "new"}}}
		require.NoError(t, s.UpsertScanPending(ctx, row))
		ids = append(ids, ScanPendingID(folder))
	}
	n, files, err := s.CountScanPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, 3, files)
	page, err := s.ListScanPending(ctx, "pending", "", 2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	rest, err := s.ListScanPending(ctx, "pending", page[1].ID, 2)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Greater(t, rest[0].ID, page[1].ID)
	var wg sync.WaitGroup
	var claims [2][]ScanPending
	var errs [2]error
	for i, run := range []string{"a", "b"} {
		wg.Go(func() { claims[i], errs[i] = s.ClaimScanPending(ctx, ids, run) })
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	got := map[string]bool{}
	for _, rows := range claims {
		for _, row := range rows {
			require.False(t, got[row.ID])
			got[row.ID] = true
			require.ErrorIs(t, s.UpsertScanPending(ctx, row), ErrScanPendingBusy)
			require.Equal(t, int64(12), row.TotalBytes)
		}
	}
	require.Len(t, got, 3)
	require.NoError(t, s.ReleaseScanPending(ctx, ids[0], errors.New("read failed")))
	row, err := s.GetScanPending(ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, "failed", row.State)
	require.Equal(t, 1, row.Attempts)
	require.Equal(t, "read failed", row.LastError)
	_, err = s.ClaimScanPending(ctx, ids[:1], "live")
	require.NoError(t, err)
	require.NoError(t, s.ReclaimStaleScanPending(ctx, func(id string) bool { return id == "live" }))
	live, err := s.ListScanPending(ctx, "processing", "", 10)
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.Equal(t, "live", live[0].RunID)
	require.NoError(t, s.DeleteScanPending(ctx, ids[0]))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.UpsertScanPending(canceled, *row), context.Canceled)
}
