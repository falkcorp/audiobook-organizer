// file: internal/server/books_t7_library_a9_test.go
// version: 1.0.0
// guid: 8d3e1f57-2a96-4c04-b7e1-9c5a0d6f3b28
// last-edited: 2026-11-28

package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a9Kind tasks.Kind = "books.ai.author-scan"

// a9Status sets the status of the fixture's scan: RunScan returns at once for a
// complete, failed or canceled scan, and each ends differently, so the status says
// whether HEAD's call was reached and what it returned.
func (f *a8Fixture) a9Status(status string) {
	f.t.Helper()
	require.NoError(f.t, f.scan.UpdateScanStatus(f.id, status))
}

// Cell: the door builds ai.author-scan, enters no stub body for it, and refuses it
// by field name on a server with no pipeline manager.
// Mutants, each killed by the named FAIL: leave "RunAIAuthorScan" out of booksT7Built
// (TestBooksT7A9_DoorBuildsTheKind: "the door leaves out"); drop pipelineManager from
// RunAIAuthorScan's Needs entry (".../a server with no pipeline manager").
func TestBooksT7A9_DoorBuildsTheKind(t *testing.T) {
	f := newA8Fixture(t)
	before := booksT7StubEntries.Load()
	res, err := f.srv.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a9Kind, "the door leaves out %s", a9Kind)
	t.Run("a server with no pipeline manager", func(t *testing.T) {
		pm := f.srv.pipelineManager
		f.srv.pipelineManager = nil
		defer func() { f.srv.pipelineManager = pm }()
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a9Kind, "pipelineManager")
	})
}

// Cell: the row is the ai_scans resource alone, the kind declares it, and HEAD's
// declaration is unchanged: every store write of internal/aiscan is the AI scan
// store's.
// Mutants, each killed by the named FAIL: map RunAIAuthorScan to books
// (TestBooksT7A9_EffectsAreTheRow: "the writer's row"); declare books too
// (".../the kind declares the row").
func TestBooksT7A9_EffectsAreTheRow(t *testing.T) {
	require.Equal(t, []string{"ai_scans"}, a4Pin(booksT7AIAuthorScanRow()), "the pinned set")
	require.Equal(t, []string{"ai_scans"}, a4Pin(booksT7WriterRows()["RunAIAuthorScan"]), "the writer's row")
	defs := a1Defs(newA8Fixture(t).srv)
	require.ElementsMatch(t, t7Res(ops.ResAIScans), tasks.CommonOf(defs[a9Kind]).Effects.WriteSet(), "the kind declares the row")
}

// Cell: the run is one gated write stamped ai_scans and reaches HEAD's RunScan, with
// its error unchanged (a failed scan's text, a cancel as ErrScanCanceled); outside
// the kind's Effects and in a preview it is refused before the pipeline.
// Mutants, each killed by the named FAIL: drop the gate
// (TestBooksT7A9_GatedRun/outside_effects: "refused before the pipeline"); stamp the
// run with books (".../live: the stamp"); wrap the run's error with fmt.Errorf("%v")
// (".../a canceled scan: the cancel passes through"); drop the need() check
// (TestBooksT7A9_NeedsRefusal: a nil-pointer panic).
func TestBooksT7A9_GatedRun(t *testing.T) {
	t.Run("live", func(t *testing.T) {
		f := newA8Fixture(t)
		w, fence := f.writer(tasks.ModeLive, a9Kind)
		require.NoError(t, w.RunAIAuthorScan(t.Context(), f.id, nil), "a complete scan returns at once")
		require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
		require.Len(t, fence.Writes(), 1, "one gated write for the call")
		require.Equal(t, []string{"ai_scans"}, stampKinds(fence), "the stamp is the whole row")
	})
	t.Run("a failed scan", func(t *testing.T) {
		f := newA8Fixture(t)
		f.a9Status("failed")
		w, _ := f.writer(tasks.ModeLive, a9Kind)
		require.ErrorContains(t, w.RunAIAuthorScan(t.Context(), f.id, nil), "already failed", "HEAD's call was reached")
	})
	t.Run("a canceled scan", func(t *testing.T) {
		f := newA8Fixture(t)
		f.a9Status("canceled")
		w, _ := f.writer(tasks.ModeLive, a9Kind)
		require.ErrorIs(t, w.RunAIAuthorScan(t.Context(), f.id, nil), aiscan.ErrScanCanceled, "the cancel passes through")
	})
	for name, c := range map[string]struct {
		mode    tasks.Mode
		effects tasks.Kind
		want    error
	}{
		"outside effects": {tasks.ModeLive, "books.diagnostics.ai-analyze", tasks.ErrOutsideEffects},
		"preview":         {tasks.ModePreview, a9Kind, tasks.ErrPreview},
	} {
		t.Run(name, func(t *testing.T) {
			f := newA8Fixture(t)
			f.a9Status("failed")
			w, fence := f.writer(c.mode, c.effects)
			err := w.RunAIAuthorScan(t.Context(), f.id, nil)
			require.ErrorIs(t, err, c.want, "refused before the pipeline")
			require.NotContains(t, err.Error(), "already failed", "refused before the pipeline")
			if c.mode == tasks.ModeLive {
				require.Empty(t, fence.Writes(), "no write was stamped")
			}
		})
	}
}

// Cell: a writer on a server with no pipeline manager refuses by name and stamps
// nothing.
// Mutant: drop the need() check from RunAIAuthorScan (TestBooksT7A9_NeedsRefusal: a
// nil-pointer panic).
func TestBooksT7A9_NeedsRefusal(t *testing.T) {
	f := newA8Fixture(t)
	f.srv.pipelineManager = nil
	w, fence := f.writer(tasks.ModeLive, a9Kind)
	require.ErrorContains(t, w.RunAIAuthorScan(t.Context(), f.id, nil), "needs Server.pipelineManager")
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: the kind run end to end, live, as the flip runs it: a complete scan is run
// and returns, every stamp is inside the kind's Effects, a missing scan_id is
// refused by the core, and no retired-family row is written.
// Mutants, each killed by the named FAIL: stamp the run with the books row
// (TestBooksT7A9_RunsTheScan: "the kind's Effects admit every stamp"); call
// store.AddOperationLog from the adapter's RunAIAuthorScan (".../retired-family
// rows").
func TestBooksT7A9_RunsTheScan(t *testing.T) {
	f := newA8Fixture(t)
	def := a1Defs(f.srv)[a9Kind]
	fence := a1Fence(def, tasks.ModeLive)
	require.NoError(t, a1RunKind(t, def, fence, `{"scan_id":`+itoa(f.id)+`}`))
	require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")
	require.Equal(t, []string{"ai_scans"}, stampKinds(fence))
	for _, prefix := range []string{"operation:", "op_result:", "operationlog:", "opsummary:", "opstate:", "opv2:"} {
		rows, err := f.st.ScanPrefix(prefix)
		require.NoError(t, err)
		require.Empty(t, rows, "retired-family rows: %s", prefix)
	}
	require.ErrorContains(t, a1RunKind(t, def, a1Fence(def, tasks.ModeLive), `{}`), "scan_id is required")
}
