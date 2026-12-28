// file: internal/server/dedup_merge_book_locks_test.go
// guid: c0493b58-e91e-4198-b589-b3cf1ec72cf2

package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// signalMergeWriter is fakeBookMergeWriter that closes called on its merge.
type signalMergeWriter struct {
	*fakeBookMergeWriter
	called chan struct{}
}

func (w *signalMergeWriter) MergeBooks(opID, keepID string, ids []string) (*merge.Result, []SkippedMergeLoser, error) {
	close(w.called)
	return w.fakeBookMergeWriter.MergeBooks(opID, keepID, ids)
}

type signalCombineWriter struct {
	*fakeBookCombineWriter
	called chan struct{}
}

func (w *signalCombineWriter) CombineBooks(ctx context.Context, opID string, ids []string, keep string, o *merge.CombineOverride) (*merge.CombineResult, error) {
	close(w.called)
	return w.fakeBookCombineWriter.CombineBooks(ctx, opID, ids, keep, o)
}

func mergeLockRun(t *testing.T, kind tasks.Kind) (*t7Host, context.Context) {
	t.Helper()
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), kind), mode: tasks.ModeLive}
	return h, tasks.NewRC(h).Context()
}

func requireWaits(t *testing.T, called <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-called:
		t.Fatal(what)
	case <-time.After(100 * time.Millisecond):
	}
}

func requireCalled(t *testing.T, called <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// A merge holds every book it writes for the whole merge, through both halves
// of the book lock: a merge touching a book another job holds (by its core ref
// or by its scan lock) waits, and a merge of other books goes on.
func TestBookMergeCore_WaitsOnlyForItsHeldBooks(t *testing.T) {
	holders := map[string]func(t *testing.T, h *t7Host) func(){
		"core ref": func(t *testing.T, h *t7Host) func() {
			rel, err := h.FakeRun.LockRefs(context.Background(), booklock.Ref("bk-2"))
			require.NoError(t, err)
			return rel
		},
		"booklock.Hold": func(t *testing.T, _ *t7Host) func() {
			rel, err := booklock.Hold(context.Background(), "bk-2")
			require.NoError(t, err)
			return rel
		},
	}
	for name, hold := range holders {
		t.Run(name, func(t *testing.T) {
			s := &Server{}
			h, ctx := mergeLockRun(t, t7KindFor(dedupBookMergeOpID))
			release := hold(t, h)

			blocked := &signalMergeWriter{fakeBookMergeWriter: &fakeBookMergeWriter{dedupCallLog: &dedupCallLog{}, mergeRes: &merge.Result{PrimaryID: "bk-1"}}, called: make(chan struct{})}
			free := &signalMergeWriter{fakeBookMergeWriter: &fakeBookMergeWriter{dedupCallLog: &dedupCallLog{}, mergeRes: &merge.Result{PrimaryID: "bk-5"}}, called: make(chan struct{})}
			done := make(chan error, 2)
			go func() {
				_, err := bookMergeCore(ctx, dedup.BookMergeParams{KeepID: "bk-1", MergeIDs: []string{"bk-2"}},
					bookMergeEnv{t7Env: dedupTestEnv(true, "op-a", nil), Writer: blocked, Lock: s.lockBooksForMerge})
				done <- err
			}()
			go func() {
				_, err := bookMergeCore(ctx, dedup.BookMergeParams{KeepID: "bk-5", MergeIDs: []string{"bk-6"}},
					bookMergeEnv{t7Env: dedupTestEnv(true, "op-b", nil), Writer: free, Lock: s.lockBooksForMerge})
				done <- err
			}()
			requireCalled(t, free.called, "a merge of books nobody held did not run")
			requireWaits(t, blocked.called, "a merge ran while one of its books was held")
			release()
			requireCalled(t, blocked.called, "the merge did not run once its book was released")
			require.NoError(t, <-done)
			require.NoError(t, <-done)
		})
	}
}

func TestBookCombineCore_WaitsOnlyForItsHeldBooks(t *testing.T) {
	s := &Server{}
	h, ctx := mergeLockRun(t, t7KindFor(dedupBookCombineOpID))
	release, err := h.FakeRun.LockRefs(context.Background(), booklock.Ref("bk-1"))
	require.NoError(t, err)

	blocked := &signalCombineWriter{fakeBookCombineWriter: &fakeBookCombineWriter{dedupCallLog: &dedupCallLog{}, res: &merge.CombineResult{}}, called: make(chan struct{})}
	free := &signalCombineWriter{fakeBookCombineWriter: &fakeBookCombineWriter{dedupCallLog: &dedupCallLog{}, res: &merge.CombineResult{}}, called: make(chan struct{})}
	done := make(chan error, 2)
	go func() {
		_, err := bookCombineCore(ctx, dedup.BookCombineParams{KeepID: "bk-1", MergeIDs: []string{"bk-2"}},
			bookCombineEnv{t7Env: dedupTestEnv(true, "op-a", nil), Writer: blocked, Lock: s.lockBooksForMerge})
		done <- err
	}()
	go func() {
		_, err := bookCombineCore(ctx, dedup.BookCombineParams{KeepID: "bk-5", MergeIDs: []string{"bk-6"}},
			bookCombineEnv{t7Env: dedupTestEnv(true, "op-b", nil), Writer: free, Lock: s.lockBooksForMerge})
		done <- err
	}()
	requireCalled(t, free.called, "a combine of books nobody held did not run")
	requireWaits(t, blocked.called, "a combine ran while its survivor was held")
	release()
	requireCalled(t, blocked.called, "the combine did not run once its book was released")
	require.NoError(t, <-done)
	require.NoError(t, <-done)
}

// Both native kinds write books per merge and say so, with the rows keyed by
// the merged books: the stale stamp on a candidate row (metadata_cache) and the
// ident: rows the book writes stage and the survivor's dirty mark (indexes).
func TestBookMergeAndCombineNative_DeclareBooksPerItem(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	perItem := t7Res(bookres.Books, bookres.MetadataCache, bookres.Indexes)
	for _, id := range []string{dedupBookMergeOpID, dedupBookCombineOpID} {
		eff := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(id))).Effects
		require.Equal(t, perItem, eff.PerItemSet(), id)
		for _, r := range perItem {
			require.Contains(t, eff.WriteSet(), r, id)
		}
	}
}
