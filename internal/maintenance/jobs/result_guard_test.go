// file: internal/maintenance/jobs/result_guard_test.go
// version: 0.1.0
// guid: 5e2a9d71-c4b8-4f36-a0e7-83d1f6b2c9a4
// last-edited: 2026-11-28

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/mediacore/storage/codec"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// coreDefaultBatchBytes is core's default core.storage.max_batch_bytes
// (core/storage/boot.go:144 defaultMaxBatchBytes, enforced at
// core/storage/batch.go:538). Core exports no accessor for it, so the cells
// restate it; the value they guard against is resultMaxBytes, 8 MiB below it.
const coreDefaultBatchBytes = 256 << 20

// The worst realistic populations the size cells build. Both jobs list their
// failures in full, so the Result follows the number of failures. The design
// target is a library of 1,000,000 book files (ten times a large personal
// library); no figure from any real library is used.
//
//   - backfill-merge-undo-pointers walks the combine and sibling-move journals
//     (merge.PointerBackfiller.Candidates). Journals grow with merges, not with
//     the library, and a merge is a deliberate act, so 100,000 journals (one for
//     every tenth book file of the design target) is far beyond any real ledger,
//     with every one failing.
//   - bulk-deluge-import walks the book_files that carry a deluge_hash and no
//     import stamp (GetBookFilesNeedingDelugeImportCore): a backlog, not the
//     whole library. The cell builds 100,000 pending files (a tenth of the
//     design target), with EVERY one failing, the largest item. What the Result
//     costs at the whole design target (every book file pending and failing,
//     about 1,334 MiB) is projected from the measured bytes per item in the
//     cell's log, and does NOT fit: that is the guard's case, not this cell's.
const (
	guardWorstJournals = 100_000
	guardWorstFiles    = 100_000
)

// guardCount is how many items a size cell builds: all of them, or a twentieth
// under -race (see result_guard_race_test.go). The assertions are per item, so
// they hold at either count; only the 100,000-item figure is the full build's.
func guardCount(full int) int {
	if raceEnabled {
		return full / 20
	}
	return full
}

// guardText is a deterministic Batman-themed string of exactly n bytes: the
// longest realistic value for a path or an error is built from it.
func guardText(seed string, n int) string {
	const filler = "Gotham City Wayne Enterprises Arkham Asylum Batcave Alfred Pennyworth "
	var sb strings.Builder
	sb.WriteString(seed)
	for sb.Len() < n {
		sb.WriteString(filler)
	}
	return sb.String()[:n]
}

// guardID is a 26-character id, the length of a ULID (what journals and book
// files are keyed by).
func guardID(prefix string, i int) string { return fmt.Sprintf("%s%0*d", prefix, 26-len(prefix), i) }

// guardMeasured is what a worst-case Result costs.
type guardMeasured struct {
	result, errText, record int
}

// measureRecord encodes the run record the way core stores it: the executor
// marshals the Result with encoding/json (resultBox.marshal), puts it and the
// Error text on a tasks.RunRecord, and core's run store writes that with
// codec.JSON (core/tasks/native.go encodeValue, putRun): uncompressed JSON, the
// tag 'j' and a {"v":N,...} envelope, so the record is the Result plus the Error
// plus a few hundred bytes (the cells log both). Checked, not assumed: the
// staging path (core/storage/batch.go stage, taskstore.PutRun) refuses no value
// below the batch limit, so core's refusal is the batch's Len against
// core.storage.max_batch_bytes. The batch also holds the run's event and index
// keys and the terminal notification; resultMaxBytes leaves 8 MiB for them.
func measureRecord(t *testing.T, res any, runErr error) guardMeasured {
	t.Helper()
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	rec := tasks.RunRecord{Result: raw}
	m := guardMeasured{result: len(raw)}
	if runErr != nil {
		rec.Error = runErr.Error()
		enc, err := json.Marshal(rec.Error)
		require.NoError(t, err)
		m.errText = len(enc)
	}
	enc, err := codec.JSON[tasks.RunRecord](1).Encode(rec)
	require.NoError(t, err)
	m.record = len(enc)
	return m
}

// worstBackfillResult builds the Result and the Error the run would return with n
// failed journals, the longest values a journal can carry (26-character ids, a
// 300-byte error, a 100-byte reason), beside every capped verdict filled to
// the cap and past it.
func worstBackfillResult(n int) (backfillPointerResult, *cappedItems[backfillPointerItem], error) {
	errMsg, reason := guardText("write undo pointer: ", 300), guardText("reason ", 100)
	detail := newCappedItems[backfillPointerItem](resultItemCap, backfillPointerPriority, backfillPointerCapped)
	detail.setByteBudget(resultMaxBytes)
	counts := backfillPointerCounts{Journals: n}
	item := func(i int, verdict string) merge.PointerBackfillItem {
		return merge.PointerBackfillItem{
			ChangeType: merge.CombineJournalPointerType, JournalID: guardID("J", i), SurvivorID: guardID("B", i),
			Status: "applied", Verdict: verdict, Reason: reason, OperationID: guardID("O", i),
		}
	}
	var failures []error
	for i := range n {
		counts.Failed++
		failures = append(failures, fmt.Errorf("journal %s: %w", guardID("J", i), errors.New(errMsg)))
		detail.add("failed", backfillPointerItem{PointerBackfillItem: item(i, ""), Error: errMsg})
	}
	for _, v := range backfillPointerCapped {
		for i := range resultItemCap + 10 {
			counts.Journals++
			detail.add(v, backfillPointerItem{PointerBackfillItem: item(i, v)})
		}
	}
	res := backfillPointerResult{Job: "backfill-merge-undo-pointers", Counts: counts, Detail: detail.result()}
	return res, detail, fmt.Errorf("backfill-merge-undo-pointers: %d of %d journals failed: %w", n, n, errors.Join(failures...))
}

// worstDelugeResult builds the Result for n pending files that ALL fail, each
// with the longest values the importer reports: a 300-byte source path, a
// 700-byte error (it names both paths), and the copy left behind (300 bytes), beside every capped status
// filled to the cap and past it.
func worstDelugeResult(n int) (bdiResult, *cappedItems[bdiItem]) {
	path, errText, leftAt := guardText("/library/incoming/", 300), guardText("import failed: ", 700), guardText("/library/", 300)
	detail := newCappedItems[bdiItem](resultItemCap, bdiResultPriority, bdiResultCapped)
	detail.setByteBudget(resultMaxBytes)
	for i := range n {
		detail.add(bdiStatusError, bdiItem{
			Status: bdiStatusError, FileID: guardID("F", i), Path: path, Error: errText, LeftAt: leftAt,
		})
	}
	for _, s := range []string{bdiStatusImported, bdiStatusWouldImport, bdiStatusInPlace, bdiStatusListNotLoaded} {
		for i := range resultItemCap + 10 {
			detail.add(s, bdiItem{Status: s, FileID: guardID("F", i), Path: path, NewPath: leftAt, Action: s})
		}
	}
	return bdiResult{Job: "bulk-deluge-import", Pending: n, ProtectedListLoaded: true, Detail: detail.result()}, detail
}

// saveCapture runs saveResult with a result setter that records what was saved.
func saveCapture[T any](g resultGuard, res any, detail *cappedItems[T], runErr error) (saved any, err error) {
	ctx := maintenance.WithResultSetter(context.Background(), func(v any) error { saved = v; return nil })
	return saved, saveResult(ctx, g, res, detail, runErr)
}

// TestResultGuard_BackfillWorstRealisticResultFitsTheRunRecord: the largest
// Result backfill-merge-undo-pointers can realistically produce (every journal
// of a 100,000-journal ledger failing) is measured, as the run record core
// stores, against the guard's limit and core's batch limit; and saveResult
// accepts it, so a run this size is saved whole rather than refused.
func TestResultGuard_BackfillWorstRealisticResultFitsTheRunRecord(t *testing.T) {
	n := guardCount(guardWorstJournals)
	res, detail, runErr := worstBackfillResult(n)

	// The floor: nothing was cut. A Result that silently dropped failures would
	// be smaller and pass the ceiling below for the wrong reason.
	require.Equal(t, n, res.Detail.Totals["failed"])
	require.Equal(t, 0, res.Detail.Omitted["failed"], "no failure may be omitted")
	require.False(t, detail.overflowed)
	require.Len(t, res.Detail.Items, n+len(backfillPointerCapped)*resultItemCap)
	for i := range n {
		require.Equal(t, guardID("J", i), res.Detail.Items[i].JournalID, "failures are listed in full, first, in order")
	}

	m := measureRecord(t, res, runErr)
	perFailure := float64(m.result+m.errText) / float64(n)
	capacity := int(float64(resultMaxBytes) / perFailure)
	t.Logf("backfill-merge-undo-pointers: %d failed journals: Result %d B, Error %d B, encoded run record %d B (%.1f MiB); "+
		"%.0f B per failure; guard limit %d B (%d MiB), core default batch limit %d B; the guard trips above about %d failed journals",
		n, m.result, m.errText, m.record, float64(m.record)/(1<<20),
		perFailure, resultMaxBytes, resultMaxBytes>>20, coreDefaultBatchBytes, capacity)
	require.Greater(t, m.record, n*700, "the measured record is too small to hold the failures it claims")
	require.Less(t, m.record, resultMaxBytes, "the worst realistic Result must fit the guard's limit")
	require.Less(t, m.record, coreDefaultBatchBytes)
	require.GreaterOrEqual(t, capacity, n)

	saved, err := saveCapture(resultGuard{job: "backfill-merge-undo-pointers", fullList: backfillPointerFullList}, res, detail, runErr)
	require.NotNil(t, saved, "the worst realistic Result must be saved")
	require.Same(t, runErr, err, "the run's own error is returned unchanged")
}

// TestResultGuard_DelugeWorstRealisticResultFitsTheRunRecord: the same for
// bulk-deluge-import with 100,000 pending files all failing, the largest item
// (long path, a 700-byte error, the copy left behind). The log line carries the
// projected size at every book file of the 1,000,000-file design target:
// those do NOT fit and are the case the guard exists for.
func TestResultGuard_DelugeWorstRealisticResultFitsTheRunRecord(t *testing.T) {
	n := guardCount(guardWorstFiles)
	res, detail := worstDelugeResult(n)

	require.Equal(t, n, res.Detail.Totals[bdiStatusError])
	require.Equal(t, 0, res.Detail.Omitted[bdiStatusError], "no failure may be omitted")
	require.False(t, detail.overflowed)
	require.Len(t, res.Detail.Items, n+4*resultItemCap)
	for i := range n {
		require.Equal(t, guardID("F", i), res.Detail.Items[i].FileID, "failures are listed in full, first, in order")
	}

	m := measureRecord(t, res, nil)
	perFile := float64(m.result) / float64(n)
	capacity := int(float64(resultMaxBytes) / perFile)
	const bookFiles = 1_000_000 // the design target of the comment above guardWorstJournals
	t.Logf("bulk-deluge-import: %d failed files: Result %d B, encoded run record %d B (%.1f MiB); %.0f B per failed file; "+
		"guard limit %d B (%d MiB), core default batch limit %d B; the guard trips above about %d failed files; "+
		"projected at every book file of the design target pending and failing: %d files = %.0f MiB",
		n, m.result, m.record, float64(m.record)/(1<<20), perFile, resultMaxBytes, resultMaxBytes>>20,
		coreDefaultBatchBytes, capacity, bookFiles, perFile*bookFiles/(1<<20))
	require.Greater(t, m.record, n*1000, "the measured record is too small to hold the failures it claims")
	require.Less(t, m.record, resultMaxBytes, "the worst realistic Result must fit the guard's limit")
	require.Less(t, m.record, coreDefaultBatchBytes)
	require.GreaterOrEqual(t, capacity, n)
	require.Greater(t, perFile*bookFiles, float64(resultMaxBytes), "the whole design target is the case the guard refuses")

	saved, err := saveCapture(resultGuard{job: "bulk-deluge-import", fullList: bdiFullList}, res, detail, nil)
	require.NoError(t, err)
	require.NotNil(t, saved, "the worst realistic Result must be saved")
}

// requireTooLarge asserts the at-limit failure: named, small, and saying where
// the full list is. totals is the exact "Totals:" text.
func requireTooLarge(t *testing.T, err error, job, totals, fullList string) {
	t.Helper()
	require.ErrorIs(t, err, ErrResultTooLarge)
	msg := err.Error()
	// The per-item error text is what made the record too large: none of it may
	// come back through the run's own error.
	require.NotContains(t, msg, "journal row unreadable")
	require.NotContains(t, msg, "already exists with different content")
	require.NotContains(t, msg, "journals failed")
	require.Contains(t, msg, job)
	require.Contains(t, msg, "too large for one run record")
	require.Contains(t, msg, "no Result was saved")
	require.Contains(t, msg, "Totals: "+totals)
	require.Contains(t, msg, "The full list is not in this run record. Where it is: "+fullList,
		"the error must say where the full list is, verbatim")
	require.Less(t, len(msg), 8<<10, "the error replaces the per-item text: it must itself fit a run record")
}

// guardBackfillWorld seeds n combine journals whose point read fails: every one
// is a failure, in the preview and the live run alike.
func guardBackfillWorld(t *testing.T, n int) *bmupUnreadableStore {
	t.Helper()
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	store := &bmupUnreadableStore{PebbleStore: ps, bad: map[string]bool{}}
	for range n {
		j := merge.NewCombineJournal("book-bruce-wayne")
		j.Status = merge.CombineJournalApplied
		j.Absorbed = []merge.CombineAbsorbed{{BookID: "book-dick-grayson"}}
		require.NoError(t, merge.WriteCombineJournal(ps, j))
		store.bad[j.ID] = true
	}
	return store
}

// runBackfill runs the job with a result setter and returns what it saved.
func runBackfill(t *testing.T, store maintenance.JobStore, limit int) (saved any, err error) {
	t.Helper()
	ctx := maintenance.WithOperationID(context.Background(), "op-backfill-guard")
	ctx = maintenance.WithResultSetter(ctx, func(v any) error { saved = v; return nil })
	err = (&backfillMergeUndoPointersJob{resultLimit: limit}).Run(ctx, store, &bdiReporter{}, true)
	return saved, err
}

// TestResultGuard_BackfillAtTheLimitFailsLoudlyAndSavesNoResult: past the limit
// the run fails with ErrResultTooLarge (saying where the full list is), saves no
// Result, and the error is small. Two ways to cross: the failures alone exceed
// the limit while collecting, and the Result alone fits but the Result with the
// Error text (which lists every failure again) does not. A positive control with
// the default limit saves the same run whole.
func TestResultGuard_BackfillAtTheLimitFailsLoudlyAndSavesNoResult(t *testing.T) {
	const failed = 60
	store := guardBackfillWorld(t, failed)
	totals := fmt.Sprintf("failed=%d, written=0, would_write=0, has_pointer=0, not_undoable=0", failed)

	// Control: the default limit saves everything, and the run still fails on
	// its failed journals (the error is the job's own).
	saved, err := runBackfill(t, store, 0)
	require.NotNil(t, saved, "control: the Result is saved at the default limit")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrResultTooLarge)
	m := measureRecord(t, saved, err)

	// Crossing 1: the failures alone are over the limit, so the collector stops
	// keeping them (overflow) and the Result is never built.
	saved, err = runBackfill(t, store, m.result/4)
	require.Nil(t, saved, "no Result, not even a partial one, is saved past the limit")
	requireTooLarge(t, err, "backfill-merge-undo-pointers", totals, backfillPointerFullList)
	require.Contains(t, err.Error(), "more than the limit")

	// Crossing 2: the Result fits and the Result with the Error text does not.
	// The collector's budget (the limit) holds the items, so the limit is set
	// between the Result's size and the sum.
	limit := m.result + m.errText/2
	require.Less(t, limit, m.result+m.errText)
	saved, err = runBackfill(t, store, limit)
	require.Nil(t, saved, "no partial Result is saved when the Error text tips it over")
	requireTooLarge(t, err, "backfill-merge-undo-pointers", totals, backfillPointerFullList)
	require.Contains(t, err.Error(), fmt.Sprintf("%d bytes", m.result+m.errText), "the exact measured size is stated")

	// A cancelled run keeps its context error's identity beside the new one.
	cres, cdetail, _ := worstBackfillResult(10)
	_, err = saveCapture(resultGuard{job: "backfill-merge-undo-pointers", limit: 1024, fullList: backfillPointerFullList}, cres, cdetail, context.Canceled)
	require.ErrorIs(t, err, ErrResultTooLarge)
	require.ErrorIs(t, err, context.Canceled)
}

// TestResultGuard_CancelledRunLogsTheTooLargeErrorAndKeepsItsContextError: core
// ends a canceled run with no Error text, so a cancelled run that trips the
// guard has neither a Result nor a reason on its record. The reason is logged by
// the job on every path, and the context error keeps its identity.
func TestResultGuard_CancelledRunLogsTheTooLargeErrorAndKeepsItsContextError(t *testing.T) {
	res, detail, _ := worstBackfillResult(10)
	buf := logtest.Capture(t, slog.LevelError)
	saved, err := saveCapture(resultGuard{job: "backfill-merge-undo-pointers", limit: 1024, fullList: backfillPointerFullList, log: bmupLog},
		res, detail, context.Canceled)
	require.Nil(t, saved)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrResultTooLarge)
	lines := buf.Lines("too large for one run record")
	require.Len(t, lines, 1, "the too-large error is logged once, at Error level")
	require.Contains(t, lines[0], "Where it is: no store holds the failed journals")
	require.Contains(t, lines[0], "ERROR")
}

// TestResultGuard_CollectorStopsKeepingPastTheBudgetButCountsEveryItem: past
// the byte budget a priority item is counted (totals exact) and not kept, so a
// run with millions of failures cannot build a multi-gigabyte list before the
// guard answers.
func TestResultGuard_CollectorStopsKeepingPastTheBudgetButCountsEveryItem(t *testing.T) {
	c := newCappedItems[bdiItem](resultItemCap, []string{bdiStatusError}, []string{bdiStatusImported})
	c.setByteBudget(4096)
	for i := range 1000 {
		c.add(bdiStatusError, bdiItem{Status: bdiStatusError, FileID: guardID("F", i), Path: guardText("/library/", 100)})
	}
	require.True(t, c.overflowed)
	require.Equal(t, 1000, c.totals[bdiStatusError], "totals stay exact")
	require.Less(t, len(c.items[bdiStatusError]), 100, "the list stopped growing at the budget")
	require.Equal(t, 1000-len(c.items[bdiStatusError]), c.omitted[bdiStatusError])

	// Without a budget every priority item is kept, as before.
	u := newCappedItems[bdiItem](resultItemCap, []string{bdiStatusError}, nil)
	for i := range 1000 {
		u.add(bdiStatusError, bdiItem{Status: bdiStatusError, FileID: guardID("F", i)})
	}
	require.False(t, u.overflowed)
	require.Len(t, u.items[bdiStatusError], 1000)
}

// guardDelugeCollisions seeds n pending files whose library destination already
// holds other bytes: the live run refuses each with an error.
func guardDelugeCollisions(t *testing.T, root string, ps *database.PebbleStore, n int) {
	t.Helper()
	srcDir := t.TempDir()
	config.SetForTest(func(c *config.Config) { c.ProtectedPaths = nil })
	book, err := ps.CreateBook(&database.Book{Title: "The Killing Joke", FilePath: srcDir})
	require.NoError(t, err)
	for i := range n {
		name := fmt.Sprintf("joker-%03d.mp3", i)
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("someone else's bytes"), 0o644))
		path := filepath.Join(srcDir, name)
		require.NoError(t, os.WriteFile(path, []byte("audio-"+name), 0o644))
		require.NoError(t, ps.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: path, DelugeHash: fmt.Sprintf("%040d", i+1)}))
	}
}

// TestResultGuard_DelugeAtTheLimitFailsLoudlyAndSavesNoResult: bulk-deluge-import
// past the limit fails with ErrResultTooLarge and saves no Result; the same run at
// the default limit saves every failure.
func TestResultGuard_DelugeAtTheLimitFailsLoudlyAndSavesNoResult(t *testing.T) {
	const failed = 60
	root, ps, store := bdiPebbleWorld(t)
	guardDelugeCollisions(t, root, ps, failed)
	run := func(limit int) (saved any, err error) {
		ctx := maintenance.WithOperationID(context.Background(), bdiOpID)
		ctx = maintenance.WithResultSetter(ctx, func(v any) error { saved = v; return nil })
		err = (&bulkDelugeImportJob{resultLimit: limit}).Run(ctx, store, &bdiReporter{}, false)
		return saved, err
	}
	totals := fmt.Sprintf("%s=%d, %s=0, %s=0, %s=0, %s=0, %s=0", bdiStatusError, failed, bdiStatusProtected,
		bdiStatusImported, bdiStatusWouldImport, bdiStatusInPlace, bdiStatusListNotLoaded)

	saved, err := run(0)
	require.NoError(t, err)
	require.NotNil(t, saved, "control: the Result is saved at the default limit")
	m := measureRecord(t, saved, nil)

	saved, err = run(m.result / 2)
	require.Nil(t, saved, "no Result, not even a partial one, is saved past the limit")
	requireTooLarge(t, err, "bulk-deluge-import", totals, bdiFullList)
}

// TestResultGuard_ShellHandsCoreAnErrorAndNoResult: the same at-limit run through
// the native shell (kindShell.run), which is what core receives: no Result bytes
// and an error naming the cause, so core stores a small failed record instead
// of one it would refuse.
func TestResultGuard_ShellHandsCoreAnErrorAndNoResult(t *testing.T) {
	store := guardBackfillWorld(t, 60)
	run := func(limit int) (json.RawMessage, error) {
		kind := tasks.Kind(kindNamePrefix + "backfill-merge-undo-pointers")
		k := kindShell{
			kind: kind,
			job:  &backfillMergeUndoPointersJob{resultLimit: limit},
			deps: KindDeps{NewStore: func(tasks.Writer) Store { return store }},
		}
		return k.run(taskstest.NewFakeRun(context.Background(), kind).RC(), nil)
	}
	out, err := run(0)
	require.Error(t, err)
	require.NotEmpty(t, out, "control: core receives the Result beside the job's own error")
	m := measureRecord(t, json.RawMessage(out), err)

	out, err = run(m.result / 4)
	require.Nil(t, out, "core receives no Result at all past the limit")
	requireTooLarge(t, err, "backfill-merge-undo-pointers",
		"failed=60, written=0, would_write=0, has_pointer=0, not_undoable=0", backfillPointerFullList)
}
