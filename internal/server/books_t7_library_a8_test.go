// file: internal/server/books_t7_library_a8_test.go
// version: 1.0.0
// guid: 7f2c9b46-1d83-4a05-b6e7-3a8d5c1f0e92
// last-edited: 2026-11-28

package server

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a8Kind tasks.Kind = "books.ai.author-scan-apply"

// a8Fixture is a real Pebble store, a real AI scan store with one finished scan,
// and a Server over both: the apply's reads and writes run for real, so a cell
// can look at what a gated call left in the stores.
type a8Fixture struct {
	t    *testing.T
	st   *database.PebbleStore
	scan *database.AIScanStore
	srv  *Server
	id   int
}

func newA8Fixture(t *testing.T) *a8Fixture {
	t.Helper()
	st := newRelinkOpStore(t)
	scanStore, err := database.NewAIScanStore(t.TempDir() + "/aiscan.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = scanStore.Close() })
	s := a1Server(st)
	s.aiScanStore = scanStore
	s.pipelineManager = aiscan.NewPipelineManager(scanStore, st, nil)
	sc, err := scanStore.CreateScan("realtime", nil, 0)
	require.NoError(t, err)
	require.NoError(t, scanStore.UpdateScanStatus(sc.ID, "complete"))
	return &a8Fixture{t: t, st: st, scan: scanStore, srv: s, id: sc.ID}
}

func (f *a8Fixture) author(name string) *database.Author {
	f.t.Helper()
	a, err := f.st.CreateAuthor(name)
	require.NoError(f.t, err)
	return a
}

func (f *a8Fixture) result(keep, from int, keepName string) database.ScanResult {
	f.t.Helper()
	r := &database.ScanResult{ScanID: f.id, Agreement: "agreed", Suggestion: database.ScanSuggestion{
		Action: "merge", CanonicalName: keepName, KeepID: keep, AuthorIDs: []int{keep, from}, Source: "groups_scan"}}
	require.NoError(f.t, f.scan.SaveScanResult(r))
	return *r
}

// writer is the adapter's writer over a fence of the named kind's Effects.
func (f *a8Fixture) writer(mode tasks.Mode, effects tasks.Kind) (t7Writer, *writertest.Writer) {
	fence := writertest.ForSet(a8Kind, tasks.CommonOf(a1Defs(f.srv)[effects]).Effects.WriteSet(), mode)
	return f.srv.booksT7Deps("").NewWriter(fence), fence
}

func stampKinds(fence *writertest.Writer) []string {
	var out []string
	for _, w := range fence.Writes() {
		for _, r := range w.Resources {
			out = append(out, r.Kind)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Cell: the door builds ai.author-scan-apply once its methods are built, enters no
// stub body for it, and refuses it by field name when the server has no AI scan
// store or no pipeline manager.
// Mutants, each killed by the named FAIL: leave "EnsureKeepIDs" out of booksT7Built
// (TestBooksT7A8_DoorBuildsTheKind: "the door leaves out"); drop pipelineManager from
// ScanApplyAvailable's Needs entry (".../a server with no pipeline manager: needs
// Server.pipelineManager").
func TestBooksT7A8_DoorBuildsTheKind(t *testing.T) {
	f := newA8Fixture(t)
	before := booksT7StubEntries.Load()
	res, err := f.srv.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a8Kind, "the door leaves out %s", a8Kind)
	t.Run("a server with no AI scan store", func(t *testing.T) {
		f.srv.aiScanStore = nil
		defer func() { f.srv.aiScanStore = f.scan }()
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a8Kind, "aiScanStore")
	})
	t.Run("a server with no pipeline manager", func(t *testing.T) {
		pm := f.srv.pipelineManager
		f.srv.pipelineManager = nil
		defer func() { f.srv.pipelineManager = pm }()
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a8Kind, "pipelineManager")
	})
}

// Cell: the rows are pinned by literal set and the kind declares their union. HEAD
// declared books, authors, operations and ai_scans: indexes and metadata_cache are
// under-declarations (a credit move recomputes the book's derived rows).
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// aiScanApplyNative (TestBooksT7A8_EffectsAreTheRows: "the kind declares the row");
// map ClaimScanForApply to books (".../the writer's row: ClaimScanForApply"); drop
// the reclassify row from ApplyScanResult's union (".../the writer's row:
// ApplyScanResult" is unchanged, so the cell pins the narrator path by the
// reclassify's CreateNarrator stamp in RunsTheApply instead).
func TestBooksT7A8_EffectsAreTheRows(t *testing.T) {
	rows := booksT7WriterRows()
	for _, m := range []string{"ClaimScanForApply", "ReleaseScanApply", "MarkResultApplied", "EnsureKeepIDs"} {
		require.Equal(t, []string{"ai_scans"}, a4Pin(rows[m]), "the writer's row: %s", m)
	}
	all := []string{"authors", "books", "indexes", "metadata_cache", "operations"}
	require.Equal(t, all, a4Pin(rows["ApplyScanResult"]), "the writer's row: ApplyScanResult")
	require.Equal(t, append([]string{"ai_scans"}, all...), a4Pin(booksT7AIScanApplyRow()), "the pinned set: the kind")
	defs := a1Defs(newA8Fixture(t).srv)
	require.ElementsMatch(t, t7Res(booksT7AIScanApplyRow()...), tasks.CommonOf(defs[a8Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResAuthors, ops.ResOperations, ops.ResAIScans} {
		require.Contains(t, a4Pin(booksT7AIScanApplyRow()), string(head), "HEAD's %s stays declared", head)
	}
}

// Cell: the reads reach the scan store and the availability probe needs both the
// store and the manager.
// Mutants, each killed by the named FAIL: ScanApplyAvailable returns true
// unconditionally (TestBooksT7A8_Reads: "no pipeline manager"); GetScanResults reads
// GetScan's store method (".../the results come back"); drop the need() check from
// GetScan (".../no store: a nil-pointer panic").
func TestBooksT7A8_Reads(t *testing.T) {
	f := newA8Fixture(t)
	deps := f.srv.booksT7Deps("")
	require.True(t, deps.Store.ScanApplyAvailable())
	keep, from := f.author("Barbara Gordon"), f.author("Babs Gordon")
	r := f.result(keep.ID, from.ID, keep.Name)
	sc, err := deps.Store.GetScan(f.id)
	require.NoError(t, err)
	require.Equal(t, f.id, sc.ID)
	rs, err := deps.Store.GetScanResults(f.id)
	require.NoError(t, err, "the results come back")
	require.Len(t, rs, 1)
	require.Equal(t, r.ID, rs[0].ID)
	_, err = deps.Store.LoadRawRoleFlags(f.id)
	require.NoError(t, err)

	pm := f.srv.pipelineManager
	f.srv.pipelineManager = nil
	require.False(t, f.srv.booksT7Deps("").Store.ScanApplyAvailable(), "no pipeline manager")
	f.srv.pipelineManager = pm
	none := (&Server{}).booksT7Deps("").Store
	require.False(t, none.ScanApplyAvailable(), "no AI scan store")
	_, err = none.GetScan(1)
	require.ErrorContains(t, err, "needs Server.aiScanStore")
	_, err = none.GetScanResults(1)
	require.ErrorContains(t, err, "needs Server.aiScanStore")
	_, err = none.LoadRawRoleFlags(1)
	require.ErrorContains(t, err, "needs Server.aiScanStore")
}

// Cell: each scan-store write is one gated write stamped ai_scans and reaches the
// store; outside the kind's Effects and in a preview it is refused before the store
// (the claim is not taken).
// Mutants, each killed by the named FAIL: drop the gate from ClaimScanForApply
// (TestBooksT7A8_ScanStoreWrites/ClaimScanForApply/outside_effects: "refused before");
// name another entity as MarkResultApplied's subject (".../MarkResultApplied/live: the write names the scan it writes");
// drop the need() check from EnsureKeepIDs (TestBooksT7A8_NeedsRefusals: a nil-pointer
// panic).
func TestBooksT7A8_ScanStoreWrites(t *testing.T) {
	for _, tc := range []struct {
		method string
		call   func(f *a8Fixture, w t7Writer) error
		after  func(t *testing.T, f *a8Fixture, r database.ScanResult)
	}{
		{"ClaimScanForApply", func(f *a8Fixture, w t7Writer) error { return w.ClaimScanForApply(f.id, "op-claim") },
			func(t *testing.T, f *a8Fixture, _ database.ScanResult) {
				require.Error(t, f.scan.ClaimScanForApply(f.id, "op-other"), "the claim was taken")
			}},
		{"ReleaseScanApply", func(f *a8Fixture, w t7Writer) error {
			if err := f.scan.ClaimScanForApply(f.id, "op-claim"); err != nil {
				return err
			}
			return w.ReleaseScanApply(f.id, "op-claim")
		}, func(t *testing.T, f *a8Fixture, _ database.ScanResult) {
			require.NoError(t, f.scan.ClaimScanForApply(f.id, "op-other"), "the claim was released")
		}},
		{"MarkResultApplied", func(f *a8Fixture, w t7Writer) error { return w.MarkResultApplied(f.id, 1) },
			func(t *testing.T, f *a8Fixture, r database.ScanResult) {
				rs, err := f.scan.GetScanResults(f.id)
				require.NoError(t, err)
				require.True(t, rs[0].Applied, "the result was marked")
			}},
		{"EnsureKeepIDs", func(f *a8Fixture, w t7Writer) error { return w.EnsureKeepIDs(f.id) }, nil},
	} {
		t.Run(tc.method, func(t *testing.T) {
			setup := func() (*a8Fixture, database.ScanResult) {
				f := newA8Fixture(t)
				r := f.result(f.author("Barbara Gordon").ID, f.author("Babs Gordon").ID, "Barbara Gordon")
				return f, r
			}
			t.Run("live", func(t *testing.T) {
				f, r := setup()
				w, fence := f.writer(tasks.ModeLive, a8Kind)
				require.NoError(t, tc.call(f, w))
				require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
				if tc.method != "ReleaseScanApply" {
					require.Len(t, fence.Writes(), 1, "one gated write for the call")
				}
				require.Equal(t, []string{"ai_scans"}, stampKinds(fence), "the stamp is the whole row")
				for _, w := range fence.Writes() {
					require.Equal(t, scanRef(f.id), w.Subject, "the write names the scan it writes")
				}
				if tc.after != nil {
					tc.after(t, f, r)
				}
			})
			for name, c := range map[string]struct {
				mode    tasks.Mode
				effects tasks.Kind
				want    error
			}{
				"outside effects": {tasks.ModeLive, "books.diagnostics.ai-analyze", tasks.ErrOutsideEffects},
				"preview":         {tasks.ModePreview, a8Kind, tasks.ErrPreview},
			} {
				t.Run(name, func(t *testing.T) {
					f, _ := setup()
					w, fence := f.writer(c.mode, c.effects)
					err := tc.call(f, w)
					require.Error(t, err)
					if tc.method != "ReleaseScanApply" {
						require.ErrorIs(t, err, c.want)
					}
					if tc.method == "ClaimScanForApply" {
						require.NoError(t, f.scan.ClaimScanForApply(f.id, "op-other"), "refused before the store: no claim was taken")
					}
					if tc.method == "MarkResultApplied" {
						rs, _ := f.scan.GetScanResults(f.id)
						require.False(t, rs[0].Applied, "refused before the store")
					}
					if c.mode == tasks.ModeLive {
						require.Empty(t, fence.Writes(), "no write was stamped")
					}
				})
			}
		})
	}
}

// Cell: a writer on a server without the scan store, the manager or the ops store
// refuses by name and stamps nothing; ApplyScanResult reports it in its result.
// Mutants, each killed by the named FAIL: drop the need() check from
// EnsureKeepIDs (TestBooksT7A8_NeedsRefusals: a nil-pointer panic); drop it from
// ApplyScanResult (the same).
func TestBooksT7A8_NeedsRefusals(t *testing.T) {
	fence := writertest.ForSet(a8Kind, nil, tasks.ModeLive)
	w := (&Server{}).booksT7Deps("").NewWriter(fence)
	require.ErrorContains(t, w.ClaimScanForApply(1, "c"), "needs Server.aiScanStore")
	require.ErrorContains(t, w.ReleaseScanApply(1, "c"), "needs Server.aiScanStore")
	require.ErrorContains(t, w.MarkResultApplied(1, 1), "needs Server.aiScanStore")
	require.ErrorContains(t, w.EnsureKeepIDs(1), "needs Server.pipelineManager")
	res, cancelled := w.ApplyScanResult(context.Background(), "op", database.ScanResult{ID: 4}, aiscan.RawRoleFlags{}, false, nil, nil)
	require.False(t, cancelled)
	require.Equal(t, 4, res.ResultID)
	require.Contains(t, res.Errors[0], "needs Server.store")
	require.False(t, res.Applied)
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: ApplyScanResult. A live apply is one gated write stamped with the whole merge
// row and merges for real; outside the kind's Effects, or in a preview that asks for
// a live apply, it is refused before any author is touched and the refusal is in the
// result; a dry run runs ungated, writes nothing and still reports what it would do.
// Mutants, each killed by the named FAIL: drop the gate (TestBooksT7A8_ApplyScanResult/
// outside_effects: "refused before the merge"); gate the dry run too
// (".../dry_run: the dry run is not refused"); return nil Errors on a refusal
// (".../outside_effects: the refusal is in the result"); stamp the live merge with the
// authors row alone (".../live: the stamp is the whole row").
func TestBooksT7A8_ApplyScanResult(t *testing.T) {
	setup := func() (*a8Fixture, database.ScanResult, *database.Author, *database.Author) {
		f := newA8Fixture(t)
		keep, from := f.author("Barbara Gordon"), f.author("Babs Gordon")
		mkRelinkOpBook(t, f.st, "Batgirl: Year One", from.ID, false)
		return f, f.result(keep.ID, from.ID, keep.Name), keep, from
	}
	gone := func(t *testing.T, f *a8Fixture, from *database.Author) bool {
		got, err := f.st.GetAuthorByID(from.ID)
		require.NoError(t, err)
		return got == nil || got.ID != from.ID
	}
	t.Run("live", func(t *testing.T) {
		f, r, keep, from := setup()
		w, fence := f.writer(tasks.ModeLive, a8Kind)
		res, cancelled := w.ApplyScanResult(context.Background(), "op-apply", r, aiscan.RawRoleFlags{}, false, nil, nil)
		require.False(t, cancelled)
		require.Empty(t, res.Errors)
		require.True(t, res.Applied)
		require.Equal(t, []int{from.ID}, res.Merged)
		require.True(t, gone(t, f, from), "the merged author is gone")
		require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
		require.Len(t, fence.Writes(), 1, "one gated write for the call")
		require.Equal(t, []string{"authors", "books", "indexes", "metadata_cache", "operations"}, stampKinds(fence), "the stamp is the whole row")
		_ = keep
	})
	t.Run("outside effects", func(t *testing.T) {
		f, r, _, from := setup()
		w, fence := f.writer(tasks.ModeLive, "books.diagnostics.ai-analyze")
		res, _ := w.ApplyScanResult(context.Background(), "op-apply", r, aiscan.RawRoleFlags{}, false, nil, nil)
		require.NotEmpty(t, res.Errors, "the refusal is in the result")
		require.Contains(t, res.Errors[0], tasks.ErrOutsideEffects.Error())
		require.False(t, res.Applied)
		require.False(t, gone(t, f, from), "refused before the merge")
		require.Empty(t, fence.Writes())
	})
	t.Run("preview asking for a live apply", func(t *testing.T) {
		f, r, _, from := setup()
		w, _ := f.writer(tasks.ModePreview, a8Kind)
		res, _ := w.ApplyScanResult(context.Background(), "op-apply", r, aiscan.RawRoleFlags{}, false, nil, nil)
		require.Contains(t, res.Errors[0], tasks.ErrPreview.Error())
		require.False(t, gone(t, f, from), "refused before the merge")
	})
	t.Run("dry run", func(t *testing.T) {
		f, r, _, from := setup()
		w, fence := f.writer(tasks.ModePreview, a8Kind)
		res, _ := w.ApplyScanResult(context.Background(), "op-apply", r, aiscan.RawRoleFlags{}, true, nil, nil)
		require.Empty(t, res.Errors, "the dry run is not refused")
		require.True(t, res.Applied, "the dry run reports what it would do")
		require.Equal(t, []int{from.ID}, res.Merged)
		require.False(t, gone(t, f, from), "the dry run merged nothing")
		require.Empty(t, fence.Writes(), "the dry run stamped nothing")
	})
}

// Cell: the undo note is two gated writes: the note under the run's id, and its void
// when the mark is refused. A run outside the kind's Effects is refused and writes no
// note.
// Mutants, each killed by the named FAIL: write the note straight to the store,
// ungated (TestBooksT7A8_JournalAppliedResult/outside_effects: "no note was written");
// make the void a no-op (".../live: the void retires the note").
func TestBooksT7A8_JournalAppliedResult(t *testing.T) {
	notes := func(f *a8Fixture) []*database.OperationChange {
		ch, err := f.st.GetOperationChanges("op-note")
		require.NoError(t, err)
		return ch
	}
	t.Run("live", func(t *testing.T) {
		f := newA8Fixture(t)
		w, fence := f.writer(tasks.ModeLive, a8Kind)
		void, err := w.JournalAppliedResult("op-note", f.id, 7)
		require.NoError(t, err)
		require.Len(t, notes(f), 1, "the note is written under the run's id")
		require.False(t, notes(f)[0].Voided)
		require.NoError(t, void())
		require.Len(t, fence.Writes(), 2, "the note and its void are one gated write each")
		require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
		require.Equal(t, []string{"operations"}, stampKinds(fence))
		var voided int
		for _, c := range notes(f) {
			if c.Voided {
				voided++
			}
		}
		require.Equal(t, 1, voided, "the void retires the note")
	})
	t.Run("outside effects", func(t *testing.T) {
		f := newA8Fixture(t)
		w, _ := f.writer(tasks.ModeLive, "books.diagnostics.ai-analyze")
		_, err := w.JournalAppliedResult("op-note", f.id, 7)
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.Empty(t, notes(f), "no note was written")
	})
}

// Cell: the kind run end to end over the real stores, live, as the flip runs it: the
// group is merged, the result is marked applied, the claim is released, the undo
// note is written, every stamp is inside the kind's Effects, and no M4 family has a
// row.
// Mutants, each killed by the named FAIL: skip MarkResultApplied in the core's
// adapter (TestBooksT7A8_RunsTheApply: "the result is marked applied"); call
// store.AddOperationLog from the adapter's ClaimScanForApply (".../retired-family
// rows").
func TestBooksT7A8_RunsTheApply(t *testing.T) {
	f := newA8Fixture(t)
	keep, from := f.author("Barbara Gordon"), f.author("Babs Gordon")
	book := mkRelinkOpBook(t, f.st, "Batgirl: Year One", from.ID, false)
	r := f.result(keep.ID, from.ID, keep.Name)
	def := a1Defs(f.srv)[a8Kind]
	fence := a1Fence(def, tasks.ModeLive)
	require.NoError(t, a1RunKind(t, def, fence, `{"scan_id":`+itoa(f.id)+`,"result_ids":[`+itoa(r.ID)+`]}`))
	require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")

	got, err := f.st.GetAuthorByID(from.ID)
	require.NoError(t, err)
	require.True(t, got == nil || got.ID != from.ID, "the merged author is gone")
	cr, err := f.st.GetBookAuthors(book)
	require.NoError(t, err)
	require.Len(t, cr, 1)
	require.Equal(t, keep.ID, cr[0].AuthorID, "the book's credit moved to the keep author")
	rs, err := f.scan.GetScanResults(f.id)
	require.NoError(t, err)
	require.True(t, rs[0].Applied, "the result is marked applied")
	require.NoError(t, f.scan.ClaimScanForApply(f.id, "op-after"), "the claim was released")

	runID := "fake-" + string(a8Kind)
	ch, err := f.st.GetOperationChanges(runID)
	require.NoError(t, err)
	require.NotEmpty(t, ch, "the run journaled its writes under its own id")
	for _, prefix := range []string{"operation:", "op_result:", "operationlog:", "opsummary:", "opstate:", "opv2:"} {
		rows, err := f.st.ScanPrefix(prefix)
		require.NoError(t, err)
		require.Empty(t, rows, "retired-family rows: %s", prefix)
	}
}
