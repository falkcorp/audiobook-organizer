// file: internal/server/batch_poller_test.go
// version: 2.2.2
// guid: c9d0e1f2-a3b4-5678-cdef-9876543210ab
// last-edited: 2026-12-12

package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBatchClient is a BatchClient serving a fixed listing and per-file results.
// unlisted batches are fetchable by id but missing from the listing, like a
// batch that has scrolled out of OpenAI's recent-100 window.
type fakeBatchClient struct {
	mu       sync.Mutex
	batches  []ai.BatchInfo
	unlisted []ai.BatchInfo
	outputs  map[string][]ai.BatchRawResult
	gets     int
	// listErr is returned alongside the listed batches (e.g. a truncated walk).
	listErr error
}

func (f *fakeBatchClient) ListProjectBatches(context.Context, time.Time) ([]ai.BatchInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ai.BatchInfo(nil), f.batches...), f.listErr
}

func (f *fakeBatchClient) GetBatch(_ context.Context, id string) (ai.BatchInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	for _, b := range append(append([]ai.BatchInfo(nil), f.batches...), f.unlisted...) {
		if b.ID == id {
			return b, nil
		}
	}
	return ai.BatchInfo{}, fmt.Errorf("no batch %s", id)
}

func (f *fakeBatchClient) DownloadBatchRaw(_ context.Context, fileID string) ([]ai.BatchRawResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.outputs[fileID], nil
}

// crashJournalStore is a real PebbleStore whose next journal write can be made
// to fail, standing in for a process killed after the handler returned but
// before the handled mark landed.
type crashJournalStore struct {
	*database.PebbleStore
	failNextJournal bool
}

func (c *crashJournalStore) SetRaw(key string, value []byte) error {
	if c.failNextJournal {
		c.failNextJournal = false
		return errors.New("killed before handled mark")
	}
	return c.PebbleStore.SetRaw(key, value)
}

func newPollerTestStore(t *testing.T) *crashJournalStore {
	t.Helper()
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	return &crashJournalStore{PebbleStore: ps}
}

func newTestPoller(t *testing.T, store database.OperationStore, client BatchClient) *BatchPoller {
	t.Helper()
	bp, err := NewBatchPoller(store, client)
	require.NoError(t, err)
	return bp
}

func TestBatchPollerRegisterAndRouting(t *testing.T) {
	bp := newTestPoller(t, newPollerTestStore(t), &fakeBatchClient{})

	called := map[string]string{}
	bp.RegisterHandler("author_dedup", func(_ context.Context, batchID, outputFileID string) error {
		called["author_dedup"] = batchID
		return nil
	})
	bp.RegisterHandler("diagnostics", func(_ context.Context, batchID, outputFileID string) error {
		called["diagnostics"] = batchID
		return nil
	})

	assert.Len(t, bp.handlers, 2)
	assert.Contains(t, bp.handlers, "author_dedup")
	assert.Contains(t, bp.handlers, "diagnostics")
}

func TestBatchPollerProcessedTracking(t *testing.T) {
	bp := newTestPoller(t, newPollerTestStore(t), &fakeBatchClient{})

	assert.False(t, bp.IsProcessed("batch_123"))

	bp.MarkProcessed("batch_123")
	assert.True(t, bp.IsProcessed("batch_123"))

	// Marking again is idempotent
	bp.MarkProcessed("batch_123")
	assert.True(t, bp.IsProcessed("batch_123"))
}

func TestBatchPollerHandlerError(t *testing.T) {
	bp := newTestPoller(t, newPollerTestStore(t), &fakeBatchClient{})

	failCount := 0
	bp.RegisterHandler("failing_type", func(_ context.Context, batchID, outputFileID string) error {
		failCount++
		return fmt.Errorf("handler error")
	})

	// Simulate calling the handler directly — on failure it should NOT be marked processed
	err := bp.handlers["failing_type"](context.Background(), "batch_fail", "file_123")
	require.Error(t, err)
	assert.Equal(t, 1, failCount)
	assert.False(t, bp.IsProcessed("batch_fail"))
}

func TestBatchMetadataHelper(t *testing.T) {
	// Test the batchMetadata helper in the ai package
	// We can't call it directly since it's unexported, but we verify the types are correct
	info := ai.BatchInfo{
		ID:           "batch_abc",
		Status:       "completed",
		Type:         "author_dedup",
		OutputFileID: "file_xyz",
		ErrorFileID:  "",
		RequestCounts: ai.RequestCounts{
			Total:     10,
			Completed: 8,
			Failed:    2,
		},
	}

	assert.Equal(t, "batch_abc", info.ID)
	assert.Equal(t, "completed", info.Status)
	assert.Equal(t, "author_dedup", info.Type)
	assert.Equal(t, 10, info.RequestCounts.Total)
	assert.Equal(t, 8, info.RequestCounts.Completed)
	assert.Equal(t, 2, info.RequestCounts.Failed)
}

// Pending is Poll's listing with nothing else: it counts what Poll would hand to
// a handler and calls no handler, no reconciler, and writes no handled mark.
func TestBatchPoller_PendingListsAndDispatchesNothing(t *testing.T) {
	client := &fakeBatchClient{batches: []ai.BatchInfo{
		{ID: "batch_done", Type: "dedup_review", Status: "completed", OutputFileID: "file_1"},
		{ID: "batch_open", Type: "dedup_review", Status: "in_progress"},
		{ID: "batch_ownerless", Type: "diagnostics", Status: "completed", OutputFileID: "file_2"},
	}}
	bp := newTestPoller(t, newPollerTestStore(t), client)
	handled, reconciled := 0, 0
	bp.RegisterHandler("dedup_review", func(context.Context, string, string) error { handled++; return nil })
	bp.RegisterReconciler("dedup_review", func(context.Context, []ai.BatchInfo, time.Time) error { reconciled++; return nil })

	n, err := bp.Pending(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "one completed batch has a handler")
	assert.Zero(t, handled, "Pending ran a handler")
	assert.Zero(t, reconciled, "Pending ran a reconciler")
	assert.False(t, bp.IsProcessed("batch_done"), "Pending journaled a handled mark")

	// Poll, over the same listing, does all three.
	n, err = bp.Poll(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, handled)
	assert.Equal(t, 1, reconciled)
	assert.True(t, bp.IsProcessed("batch_done"))

	// A handled batch is no longer pending.
	n, err = bp.Pending(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
}
