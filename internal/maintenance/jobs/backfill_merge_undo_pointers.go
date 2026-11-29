// file: internal/maintenance/jobs/backfill_merge_undo_pointers.go
// version: 1.3.2
// guid: 844f88c2-fda0-43f4-bf8d-e4e35ca38b0c
// last-edited: 2026-11-09

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

func init() { maintenance.Register(&backfillMergeUndoPointersJob{}) }

// The job hands its own store to merge.NewPointerBackfiller, so JobStore must
// carry everything the backfill reads and writes. Checked here at compile time:
// there is no runtime assertion left to fail in prod.
var _ merge.PointerBackfillStore = maintenance.JobStore(nil)

var bmupLog = logger.New("backfill-merge-undo-pointers")

// backfillMergeUndoPointersJob gives every combine journal and sibling-move
// journal written before the merge cores journaled their own undo pointer
// (merge/undo_pointer.go) a pointer row, so POST /operations/:id/revert can
// undo it. Until a journal has one it has no HTTP undo: its only other way
// back was POST /merge/undo/:journal_id or /merge/sibling-undo/:journal_id,
// which the Operations page never offered and which 01-P81h retired (both
// answer 410 Gone). Run this job (preview, then apply) before a build with
// that retirement reaches prod.
//
// Each journal gets a fresh correlation id of its own, never this job's
// operation id: reverting the backfill must never undo every historical
// combine at once. The ids are in this run's Result (journal -> operation_id),
// and the pointer is on the survivor, so GET /audiobooks/:id/changes lists it
// too.
//
// Every journal gets a verdict: written (with the new id), would_write
// (preview), has_pointer (with the existing pointer's id), not_undoable (with
// the reason: undone, aborted, a CombineBooks journal left pending, a refused
// combine's emptied journal) or failed. The run's Result carries the exact
// count of each, and lists the journals under the shared cap
// (cappedItems): failed journals in full and first, every other verdict up to
// resultItemCap, with the number omitted per verdict stated. A preview writes
// no pointer. Per-journal rows used to be written as op_result: rows; they are
// not (the tasks flip retires that family, and no reader of them existed).
//
// Every combine journal old enough to need a pointer predates the
// survivor-numbering marker (CombineJournal.SurvivorNumbering is ""), which
// the undo reads as "may change", the old rule. Reverting one of these
// combines therefore also puts the survivor's own tracks back to their
// pre-combine disc/track numbers, so a renumbering made after the combine is
// reverted with it. The job description says so.
type backfillMergeUndoPointersJob struct {
	// resultLimit overrides resultMaxBytes (zero uses it). Only a test sets it.
	resultLimit int
}

func (j *backfillMergeUndoPointersJob) ID() string       { return "backfill-merge-undo-pointers" }
func (j *backfillMergeUndoPointersJob) Name() string     { return "Backfill Merge Undo Pointers" }
func (j *backfillMergeUndoPointersJob) Category() string { return "library" }
func (j *backfillMergeUndoPointersJob) Description() string {
	return "Gives every older combine and sibling-move journal an undo pointer so Operations > Revert can undo it (preview first). " +
		"Reverting an older combine also puts the kept book's own tracks back to their pre-combine disc/track numbers, " +
		"undoing any renumbering made since"
}

// DefaultParams advertises dry_run:true, which the dispatcher and the op
// bridge apply when dry_run is omitted, so only an explicit "dry_run": false
// writes pointers.
func (j *backfillMergeUndoPointersJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}

// CanResume is false: a re-run skips every journal that already has a live
// pointer, so it picks up where an interrupted run stopped with no checkpoint.
func (j *backfillMergeUndoPointersJob) CanResume() bool { return false }

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *backfillMergeUndoPointersJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}

// backfillPointerItem is one journal in the run's Result: what the backfill
// decided, and the error when it failed.
type backfillPointerItem struct {
	merge.PointerBackfillItem
	Error string `json:"error,omitempty"`
}

// backfillPointerResult is the run's Result. Size: the four capped verdicts
// list at most 4 x resultItemCap items (about 350 KB), and every failed journal
// is listed in full with its error, so the size follows the number of failures.
// Measured by result_guard_test.go: 100,000 failed journals (26-byte ids, a
// 300-byte error each) are a 62.2 MB Result plus 33.8 MB of Error text, a 96.0 MB
// run record (960 B per failure), and the guard trips at about 270,000 failed
// journals.
// The run's Error text lists every failure again (errors.Join below), and
// saveResult counts it with the Result against resultMaxBytes
// (result_guard.go): a run that would exceed it fails with ErrResultTooLarge
// and saves no Result.
type backfillPointerResult struct {
	Job    string                                 `json:"job"`
	DryRun bool                                   `json:"dry_run"`
	Counts backfillPointerCounts                  `json:"counts"`
	Detail cappedItemsResult[backfillPointerItem] `json:"detail"`
}

// backfillPointerStatuses are the verdicts the Result groups by: failed is
// listed in full and first, the rest are capped.
var (
	backfillPointerPriority = []string{"failed"}
	backfillPointerCapped   = []string{merge.PointerBackfillWritten, merge.PointerBackfillWouldWrite, merge.PointerBackfillHasPointer, merge.PointerBackfillNotUndoable}
)

// backfillPointerFullList is where a failed journal is recorded besides the
// Result (ErrResultTooLarge quotes it). Checked against the code: the only
// per-journal record of a failure is the Warn line below, which the Activity
// feed taps (internal/books/logging.go tapActivity) into its entries: a tap
// with a bounded queue (activityTapQueue records, a full queue drops) and
// bounded retention, not a store keyed to the run.
const backfillPointerFullList = "no store holds the failed journals and their errors. This process logs one line per failed " +
	"journal (subsystem backfill-merge-undo-pointers, \"journal failed\": journal id, type, error), and the " +
	"Activity feed taps those lines best-effort (its queue drops lines when full, and system-log retention prunes " +
	"them). Running the job again lists the failed journals in a Result again only once their number has fallen " +
	"below what a Result can hold: until then a re-run over the same failures fails the same way and those " +
	"per-journal lines are the only list. If the failure came while its pointer was being written, a run that " +
	"does reach the journal reports has_pointer or failed, which says whether one was left"

// backfillPointerCounts tallies the run's verdicts.
type backfillPointerCounts struct {
	Journals    int `json:"journals"`
	Written     int `json:"written"`
	WouldWrite  int `json:"would_write"`
	HasPointer  int `json:"has_pointer"`
	NotUndoable int `json:"not_undoable"`
	Failed      int `json:"failed"`
}

// Run reads the undo ledger ONCE, outside the merge lock, for the pointers
// that already exist (merge.PointerBackfiller.NewIndex), then walks the
// journals one at a time. The walk is sequential on purpose, not a missing
// worker pool: each journal is decided and written under the process-wide
// merge lock (merge.PointerBackfiller.Backfill), which is what keeps the
// backfill from giving a merge in flight a second pointer, and parallel
// workers would only queue on that lock. Under the lock each journal costs a
// point read of the journal and at most one row write; only a journal created
// while the backfill runs also needs a ledger read of its survivor. So the
// lock is never held across a ledger scan, and merges interleave between
// journals.
func (j *backfillMergeUndoPointersJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	pb := merge.NewPointerBackfiller(store)
	items, err := pb.Candidates()
	if err != nil {
		return fmt.Errorf("backfill-merge-undo-pointers: list journals: %w", err)
	}
	idx, err := pb.NewIndex()
	if err != nil {
		return fmt.Errorf("backfill-merge-undo-pointers: %w", err)
	}
	reporter.SetTotal(len(items))
	bmupLog.Info("starting journals=%d dry_run=%t", len(items), dryRun)

	counts := backfillPointerCounts{Journals: len(items)}
	guard := resultGuard{job: j.ID(), limit: j.resultLimit, fullList: backfillPointerFullList, log: bmupLog}
	detail := newCappedItems[backfillPointerItem](resultItemCap, backfillPointerPriority, backfillPointerCapped)
	detail.setByteBudget(guard.max())
	// finish saves the Result on every exit past this point, a cancelled run
	// included, because the journals decided so far are what an operator needs.
	// A Result too large for one run record is not saved: the run fails with
	// ErrResultTooLarge (saveResult).
	finish := func(runErr error) error {
		res := backfillPointerResult{Job: j.ID(), DryRun: dryRun, Counts: counts, Detail: detail.result()}
		return saveResult(ctx, guard, res, detail, runErr)
	}
	var failures []error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return finish(err)
		}
		out, berr := pb.Backfill(idx, item, dryRun)
		reporter.Increment()
		if berr != nil {
			counts.Failed++
			failures = append(failures, fmt.Errorf("journal %s: %w", item.JournalID, berr))
			bmupLog.Warn("journal failed journal=%s type=%s err=%s",
				logger.SanitizeLogValue(item.JournalID), item.ChangeType, logger.SanitizeLogValue(berr.Error()))
			detail.add("failed", backfillPointerItem{PointerBackfillItem: out, Error: berr.Error()})
			continue
		}
		switch out.Verdict {
		case merge.PointerBackfillWritten:
			counts.Written++
		case merge.PointerBackfillWouldWrite:
			counts.WouldWrite++
		case merge.PointerBackfillHasPointer:
			counts.HasPointer++
		case merge.PointerBackfillNotUndoable:
			counts.NotUndoable++
		}
		// Every journal is counted under its verdict, and listed up to the cap:
		// the undo id written, or the existing pointer's (has_pointer), or why
		// it has none (not_undoable).
		detail.add(out.Verdict, backfillPointerItem{PointerBackfillItem: out})
	}

	summary, _ := json.Marshal(counts)
	msg := fmt.Sprintf("backfill-merge-undo-pointers complete (dry_run=%t): %s", dryRun, summary)
	bmupLog.Info("%s", msg)
	reporter.Log("info", msg, nil)
	if len(failures) > 0 {
		return finish(fmt.Errorf("backfill-merge-undo-pointers: %d of %d journals failed: %w", len(failures), len(items), errors.Join(failures...)))
	}
	return finish(nil)
}
