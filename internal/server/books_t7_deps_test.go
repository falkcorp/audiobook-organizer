// file: internal/server/books_t7_deps_test.go
// guid: 2119b7c9-d4c0-4587-88be-03125142a50a

package server

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit/enqtest"
)

func t7BooksInputs() T7TaskInputs {
	return T7TaskInputs{
		Server:       &Server{},
		StandDownKey: tasks.Key("books.library.scan"),
		Schedules:    func(tasks.Kind) *tasks.Schedule { return nil },
	}
}

func TestT7TaskLists_RefusesMissingInputs(t *testing.T) {
	_, err := T7TaskLists(T7TaskInputs{})
	require.ErrorContains(t, err, "Server")
	require.ErrorContains(t, err, "StandDownKey")
	require.ErrorContains(t, err, "Schedules")
}

func TestT7TaskLists_BuildsEveryServerKind(t *testing.T) {
	defs, err := T7TaskLists(t7BooksInputs())
	require.NoError(t, err)
	want := t7KindList(&Server{}, t7Deps{}, nil)
	require.Len(t, defs, len(want))
	seen := map[tasks.Kind]bool{}
	for i, d := range defs {
		require.Equal(t, want[i].Kind(), d.Kind())
		require.False(t, seen[d.Kind()], "%s twice", d.Kind())
		seen[d.Kind()] = true
		require.Empty(t, tasks.Problems(d), d.Kind())
	}
}

func TestT7Passthrough_NamesWriterMethods(t *testing.T) {
	methods := t7WriterMethods()
	for _, m := range t7Passthrough {
		require.Contains(t, methods, m)
	}
}

// Every writing kind's rows stamp each gated method with exactly the kind's own
// declared books writes, so no call can be refused for a resource its kind did
// not declare; a ReadOnly kind has none.
func TestT7KindRows_AreEachKindsOwnWrites(t *testing.T) {
	defs, _ := booksT7Lists(t7BooksInputs())
	rows := t7KindRows(defs)
	gated := slices.DeleteFunc(t7WriterMethods(), func(m string) bool { return slices.Contains(t7Passthrough, m) })
	for _, d := range defs {
		var want []bookres.Resource
		for _, r := range tasks.CommonOf(d).Effects.WriteSet() {
			if r.Module == writer.Module {
				want = append(want, bookres.Resource(r.Kind))
			}
		}
		got, ok := rows[d.Kind()]
		if len(want) == 0 {
			require.False(t, ok, "%s writes nothing and has rows", d.Kind())
			continue
		}
		require.True(t, ok, "%s writes %v and has no rows", d.Kind(), want)
		require.Len(t, got, len(gated), d.Kind())
		for _, m := range gated {
			require.ElementsMatch(t, want, got[m], "%s %s", d.Kind(), m)
		}
		for _, m := range t7Passthrough {
			require.NotContains(t, got, m, "%s: passthrough %s has a row", d.Kind(), m)
		}
	}
}

// t7RecordingWriter records each gated write and runs none: the store behind
// the zero Server is never reached.
type t7RecordingWriter struct {
	writes []tasks.Write
	refuse error
}

func (r *t7RecordingWriter) Do(_ context.Context, w tasks.Write, _ func(context.Context) ([]tasks.Change, error)) error {
	r.writes = append(r.writes, w)
	return r.refuse
}
func (*t7RecordingWriter) MarkRowApplied(context.Context, string)           {}
func (*t7RecordingWriter) RowApplied(context.Context, string) (bool, error) { return false, nil }

func t7BooksWriterFor(t *testing.T, kind tasks.Kind, mode tasks.Mode, rec tasks.Writer) t7Writer {
	t.Helper()
	_, deps := booksT7Lists(t7BooksInputs())
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), kind), mode: mode, w: rec}
	return deps.NewWriter(tasks.NewRC(h))
}

func TestBooksT7Writer_StampsTheRunsKind(t *testing.T) {
	kind := t7KindFor(batchApplyRefusalsResetOpID)
	rec := &t7RecordingWriter{}
	w := t7BooksWriterFor(t, kind, tasks.ModeLive, rec)

	require.NoError(t, w.DeleteRawBatch([]string{"k"}))
	require.Len(t, rec.writes, 1)
	require.Equal(t, "books.DeleteRawBatch", rec.writes[0].Name)
	require.Equal(t, t7Res(bookres.Books), rec.writes[0].Resources)

	// A passthrough is not a gate call.
	w.FlushActivityOp("op")
	require.Len(t, rec.writes, 1)
}

func TestBooksT7Writer_RefusalLeavesTheCallUncalled(t *testing.T) {
	kind := t7KindFor(batchApplyRefusalsResetOpID)
	refused := errors.New("refused")
	rec := &t7RecordingWriter{refuse: refused}
	w := t7BooksWriterFor(t, kind, tasks.ModePreview, rec)

	require.ErrorIs(t, w.DeleteRawBatch([]string{"k"}), refused)
	// A method with no error to return logs the refusal instead.
	w.EmitActivityInfo("op", "t", "s", "summary")
	require.Len(t, rec.writes, 2)
}

func TestBooksT7Writer_ReadOnlyKindWritesNothing(t *testing.T) {
	kind := t7KindFor(librarySizeRefreshOpID)
	w := t7BooksWriterFor(t, kind, tasks.ModeLive, nil)
	err := w.DeleteRawBatch(nil)
	require.ErrorIs(t, err, tasks.ErrOutsideEffects)
}

// t7EnqHost is t7Host that records what the run enqueues.
type t7EnqHost struct {
	*t7Host
	kinds  []tasks.Kind
	params []any
}

func (h *t7EnqHost) Enqueue(kind tasks.Kind, params any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	h.kinds = append(h.kinds, kind)
	h.params = append(h.params, params)
	return tasks.RunRef{ID: tasks.RunID("child-1")}, nil
}

// The bulk fetch's continuation is a child run of the same kind, queued
// through the run, and the definition declares it.
func TestBooksT7Writer_ContinuationIsAChildOfTheSameKind(t *testing.T) {
	kind := t7KindFor(bulkMetadataFetchOpID)
	defs, deps := booksT7Lists(t7BooksInputs())
	h := &t7EnqHost{t7Host: &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), kind), mode: tasks.ModeLive, w: &t7RecordingWriter{}}}
	w := deps.NewWriter(tasks.NewRC(h))

	next := bulkMetadataFetchV2Params{Continuation: 2}
	id, err := w.EnqueueContinuation(context.Background(), next, opActorIdentity{userID: "u"})
	require.NoError(t, err)
	require.Equal(t, "child-1", id)
	require.Equal(t, []tasks.Kind{kind}, h.kinds)
	require.Equal(t, []any{next}, h.params)

	require.Equal(t, []tasks.Kind{kind}, tasks.CommonOf(t7ByKind(t, defs, kind)).Enqueues)
}

// The kit cell over the server kinds that enqueue. Its body enqueues only
// at the end of a chain link that left work behind, which the cell's zero
// params and absent store never reach, so the declaration is Unseen here and
// TestBooksT7Writer_ContinuationIsAChildOfTheSameKind is its hand pin.
func TestEnqueues_ServerKindsDeclareWhatTheirBodiesEnqueue(t *testing.T) {
	kind := t7KindFor(bulkMetadataFetchOpID)
	defs, _ := booksT7Lists(t7BooksInputs())
	scan := t7KindFor(libraryScanOpID)
	rep := enqtest.Check(t, t7ByKind(t, defs, kind), t7ByKind(t, defs, scan), t7ByKind(t, defs, libraryScanFullKind), t7ByKind(t, defs, scanProcessKind))
	// The scan kinds enqueue books.library.scan-process only after discovery
	// staged pending folders in a real store, which the cell's host lacks. Both
	// sites (PerformFastScan's enqueue and runPending's next batch) pass the
	// scanProcessKind constant, and internal/arch's enqueueSites pins their count.
	enqtest.AssertUnseen(t, rep, map[tasks.Kind][]tasks.Kind{
		kind:                {kind},
		scan:                {scanProcessKind},
		libraryScanFullKind: {scanProcessKind},
		scanProcessKind:     {scanProcessKind},
	})
}

// books.library.scan-process drains the pending queue through ProcessPending.
// That call had no gate row while it was named outside t7Writer, so every run
// on prod failed in ~20ms with "method has no resource row: ProcessPending"
// and the queue never drained. It must reach the run's writer.
func TestBooksT7Writer_ScanProcessReachesTheGate(t *testing.T) {
	rec := &t7RecordingWriter{}
	w := t7BooksWriterFor(t, scanProcessKind, tasks.ModeLive, rec)

	require.NoError(t, w.ProcessPending(context.Background(), func() error { return nil }))
	require.Len(t, rec.writes, 1)
	require.Equal(t, "books.ProcessPending", rec.writes[0].Name)
}

// A chained scan batch must not jump the queue: jobs already waiting on the
// scan's books (most of them low priority) get a turn between batches.
func TestScanProcess_NextBatchQueuesAtLowPriority(t *testing.T) {
	var req tasks.StartRequest
	nextBatchPriority(&req)
	require.Equal(t, tasks.PriorityLow, req.Priority)
}
