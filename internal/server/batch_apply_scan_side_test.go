// file: internal/server/batch_apply_scan_side_test.go
// guid: 8be812e1-2af6-4a55-9d7c-28c4c3fd82df

package server

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

func (p *batchApplyCtxProbe) applied(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.seen[id]
	return ok
}

// A book's apply runs only while it holds the core ref of every book it may
// write (the book and its version group) and the book's scan lock: a book a
// scan batch holds, or one the scanner is reading, waits, and the rest of the
// batch goes on.
func TestBatchApplyCore_EachBookWaitsForItsLocksOnly(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.metadata.batch-apply-cached"), mode: tasks.ModeLive}
	copyRef := tasks.ResID("books", string(bookres.Books), "b1-copy")
	releaseCore, err := h.FakeRun.LockRefs(context.Background(), copyRef)
	require.NoError(t, err)
	scanHold, err := scanlock.Books.LockSet(context.Background(), []string{"b2"})
	require.NoError(t, err)
	probe := &batchApplyCtxProbe{seen: map[string][2]bool{}}
	env := batchApplyEnv{
		t7Env:  t7Env{Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {}, Canceled: func() bool { return false }, Touch: func() {}, Checkpoint: func(any) error { return nil }, Items: t7NativeItems(tasks.NewRC(h), tasks.Fixed(4, "test"))},
		Writer: probe,
		StandDown: func(context.Context, string) (t7Hold, error) {
			return t7Hold{Finish: func(err error) error { return err }}, nil
		},
		LockSet: func(id string) []string {
			if id == "b1" {
				return []string{"b1", "b1-copy"}
			}
			return []string{id}
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- batchApplyCore(context.Background(), batchApplyOpParams{BookIDs: []string{"b1", "b2", "b3"}}, env)
	}()
	require.Eventually(t, func() bool { return probe.applied("b3") }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.False(t, probe.applied("b1"), "b1 applied while its version copy's ref was held")
	require.False(t, probe.applied("b2"), "b2 applied while the scanner held it")
	releaseCore()
	require.Eventually(t, func() bool { return probe.applied("b1") }, 5*time.Second, 10*time.Millisecond)
	require.False(t, probe.applied("b2"))
	scanHold.Release()
	require.NoError(t, <-done)
	require.True(t, probe.applied("b2"))
}

// The native kind writes books per item and says so; nothing else it writes is
// per item, and the write fence is the apply path's.
func TestBatchApplyNative_DeclaresBooksPerItem(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	eff := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(batchApplyCachedOpID))).Effects
	// The book and the rows keyed by it (its cache rows, metadata_cache, and
	// the ident: rows its write stages, indexes), written under the book's
	// lock in the same item.
	require.Equal(t, t7Res(bookres.Books, bookres.MetadataCache, bookres.Indexes), eff.PerItemSet())
	require.True(t, slices.Equal(t7ApplyPathWrites().WriteSet(), eff.WriteSet()))
}
