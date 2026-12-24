// file: internal/server/scan_process_limit_test.go
// guid: 0381c15a-4082-47bc-b4a1-1bc88f0bba7a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// enqueueHost records what a run enqueues, which the fake run does not model.
type enqueueHost struct {
	*taskstest.FakeRun
	queued []processParams
}

func (h *enqueueHost) Enqueue(_ tasks.Kind, p any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	h.queued = append(h.queued, p.(processParams))
	return tasks.RunRef{}, nil
}

// drainChain starts a run with p and follows the batches it chains, returning
// each batch's params. The queued folders' files do not exist, so every batch
// parks its folders and no scan pipeline runs.
func drainChain(t *testing.T, folders int, p processParams) ([]processParams, map[string]any) {
	t.Helper()
	old := config.AppConfig.AutoOrganize
	config.AppConfig.AutoOrganize = false
	t.Cleanup(func() { config.AppConfig.AutoOrganize = old })
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	root := t.TempDir()
	for i := range folders {
		folder := filepath.Join(root, fmt.Sprintf("Book %d", i))
		require.NoError(t, db.UpsertScanPending(t.Context(), database.ScanPending{Folder: folder, Root: root, Files: []database.ScanPendingFile{{Path: filepath.Join(folder, "a.mp3")}}}))
	}
	s := &Server{store: db, scanService: scanner.NewScanService(db)}
	s.SetPendingBatchSize(func() int { return 2 })

	var batches []processParams
	for range folders + 2 {
		host := &enqueueHost{FakeRun: taskstest.NewFakeRun(context.Background(), scanProcessKind)}
		out := map[string]any{}
		require.NoError(t, s.runPending(tasks.NewRC(host), p, out))
		if len(host.queued) == 0 {
			return batches, out
		}
		require.Len(t, host.queued, 1)
		p = host.queued[0]
		batches = append(batches, p)
	}
	t.Fatal("the chain never ended")
	return nil, nil
}

func batchSizes(batches []processParams) []int {
	sizes := []int{}
	for _, b := range batches {
		sizes = append(sizes, len(b.IDs))
	}
	return sizes
}

func TestScanProcessFolderLimit(t *testing.T) {
	t.Run("no limit drains the queue", func(t *testing.T) {
		batches, out := drainChain(t, 7, processParams{})
		require.Equal(t, []int{2, 2, 2, 1}, batchSizes(batches))
		require.NotContains(t, out, "folder_limit_reached")
	})
	t.Run("a limit bounds the whole chain", func(t *testing.T) {
		batches, out := drainChain(t, 7, processParams{MaxFolders: 5, SkipOrganize: true})
		require.Equal(t, []int{2, 2, 1}, batchSizes(batches))
		for _, b := range batches {
			require.True(t, b.SkipOrganize, "every batch of the chain skips organize")
		}
		require.Equal(t, true, out["folder_limit_reached"])
		require.Equal(t, true, out["organize_skipped"])
	})
	t.Run("a batch that fills its limit starts nothing", func(t *testing.T) {
		batches, out := drainChain(t, 3, processParams{IDs: []string{"gone"}, MaxFolders: 1})
		require.Empty(t, batches)
		require.Equal(t, true, out["folder_limit_reached"])
	})
}

func TestScanProcessParams(t *testing.T) {
	for _, bad := range []string{`{"max_folders":-1}`, `{"ids":["a","b"],"max_folders":1}`} {
		_, err := decodeProcessParams(json.RawMessage(bad))
		require.Error(t, err, bad)
	}
	keys := map[string]bool{}
	for _, raw := range []string{`{}`, `{"max_folders":5}`, `{"max_folders":6}`, `{"skip_organize":true}`} {
		key, err := processKey(json.RawMessage(raw))
		require.NoError(t, err)
		require.NotEmpty(t, key)
		keys[key] = true
	}
	require.Len(t, keys, 4, "a bounded start must not be merged into a different one")
}

// A scan of one folder stops after what it found; a library scan's batches go
// on to the rest of the queue.
func TestEnqueueScanFolders_BoundedForOneFolder(t *testing.T) {
	for _, bounded := range []bool{true, false} {
		var got []int
		require.NoError(t, enqueueScanFolders([]string{"a", "b", "c"}, 2, bounded, func(p processParams) error {
			got = append(got, p.MaxFolders)
			return nil
		}))
		want := []int{0, 0}
		if bounded {
			want = []int{2, 1}
		}
		require.Equal(t, want, got)
	}
}

// organizeService and the store are nil: reaching either panics.
func TestAutoOrganizeSkippedForTheRun(t *testing.T) {
	old := config.AppConfig.AutoOrganize
	config.AppConfig.AutoOrganize = true
	t.Cleanup(func() { config.AppConfig.AutoOrganize = old })
	libroot.SetForTest(t, t.TempDir())
	(&Server{}).autoOrganizeScannedBooks(withoutAutoOrganize(t.Context()), []scanner.Book{{FilePath: "/x.m4b"}}, logger.New("test"))
}
