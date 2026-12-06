// file: core/internal/executor/restore_sweep.go
// version: 0.1.1
// guid: 5b0e7c34-9a1d-4e62-8f3b-c4d7a2e91f06
// last-edited: 2026-12-06

package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// The reasons a restore sweep records on the run and on its event. A restored
// store carries its run rows as they were (tasks/stores.go, RunRecord.Origin),
// so a record that was queued, waiting, running, quiesced or awaiting a decision
// when the archive was taken names an Actor, an Origin and checks computed
// before the restore and for a store that is gone. None of that is carried
// forward: the run ends here, and whoever wants the work starts it again under
// their own identity (a person) or the schedule starts it (a system origin).
const (
	// ReasonRestoreInterrupted is the reason of a run a person started.
	ReasonRestoreInterrupted = "interrupted by a restore"
	// ReasonRestoreDropped is the reason of a run a system origin started.
	ReasonRestoreDropped = "dropped by a restore"
	// ReasonRestorePlanDropped is the reason of a plan (a succeeded Preview run)
	// whose approval a restore ended: it was computed against the store as it
	// stood before the restore, so approving it afterwards would apply a stale
	// plan. It is the plan's listing reason and the reason an approval is refused
	// with.
	ReasonRestorePlanDropped = "dropped by a restore; run the preview again"
)

// The count families SweepRestoredRuns returns. The per-kind families are the
// family name, a dot and the kind.
const (
	CountRunsDropped     = "tasks_dropped_by_restore"
	CountRunsInterrupted = "tasks_interrupted_by_restore"
	// CountRunsUndecodable counts a row the sweep cannot read and leaves as it
	// is: it does not decode, it names another run's ID or no kind, its key is
	// not a run key, or it is a succeeded Preview whose event pages do not decode.
	CountRunsUndecodable = "tasks_undecodable_by_restore"
	// CountPlansRetired counts the plans whose approval the restore ended.
	CountPlansRetired = "tasks_plans_retired_by_restore"
	// CountIndexRemoved and CountIndexAdded count the dispatch-queue and index
	// entries the restore reconciled against the run rows (ReconcileIndexes).
	// CountRunsEndedNoEvent counts runs ended by the row write alone because
	// their event pages do not decode (a subset of the counted dropped and
	// interrupted runs).
	CountRunsEndedNoEvent = "tasks_runs_ended_without_event_by_restore"
	CountIndexRemoved     = "tasks_index_entries_removed_by_restore"
	CountIndexAdded       = "tasks_index_entries_added_by_restore"
)

// RestoreSweepDeps is what the restore hook hands SweepRestoredRuns: the native
// stores over c/tasks/ and nothing of the executor, which does not exist yet
// when P4d runs the hooks.
type RestoreSweepDeps struct {
	// Runs is the run store; every transition goes through its Transition and
	// AppendEvent, the same CAS path the executor's own moves take.
	Runs tasks.RunStore
	// Store is the staging layer over c/tasks/. The sweep lists the run ROWS (the
	// run/ family) through it, not an index entry: an archive's state and queue
	// indexes are as forgeable as its fields, and a row an index does not name
	// would never be seen by Unfinished. It opens each run's batch and
	// reconciles the indexes against the rows.
	Store *taskstore.Store
	// RunKey names this restore run (kernel.hookRunKey): the restore intent's ID or
	// the ID of a run with no intent, minted on the live host and kept outside the
	// store. The sweep stages a tally of what it did under it, in the batch that
	// did it, and every call reports the totals from that tally, so a call that
	// finds nothing left to do (the hooks re-run after a crash between the tasks
	// hook and the audit hook) reports what the first call did instead of zero.
	// Empty is a run with no key: no tally is kept and the counts are this call's
	// own (the "never skip" reading auth gives an empty key).
	RunKey string
	// Now stamps Finished and the event; nil is the wall clock.
	Now func() time.Time
	// Log reports what the sweep did; nil discards.
	Log *slog.Logger
}

// SweepRestoredRuns is the record-level answer to a restore (F5-18 promise 32):
// every run that is not in a terminal state is ended, whatever it was doing, and
// no plan computed before the restore stays approvable.
//
//   - A run of a system origin (its Origin is set, or its Actor is a system
//     actor) is dropped with ReasonRestoreDropped: the schedule, the outbox or
//     the parent that started it starts it again if the restored store still
//     wants it.
//   - Any other run, which a person or a client started, is ended
//     interrupted_dropped with ReasonRestoreInterrupted: it stays in the
//     listing with that reason, and the person starts a new run under their
//     own identity, which is checked afresh. The stored run is never resumed,
//     and it is not parked at awaiting_decision or interrupted either, because
//     both lead back to a re-queue of the stored record (Decide(Resume), the
//     next boot's resume sweep), on the stored Actor.
//   - A plan (a succeeded Preview run) that no one has decided gets a reject
//     event and ReasonRestorePlanDropped as its listing reason, whatever its
//     age: its rows were computed against a store that the restore replaced.
//     An approval of it is refused with that reason (executor.undecided).
//   - A run row that cannot be read (it does not decode or it names another
//     run's ID or no kind), a key under the run rows that is not a run row's key
//     (any depth but run/<id>), and a succeeded Preview
//     whose event pages do not decode (its approval reads them first and is
//     refused), is counted, logged and left as it is, and the sweep goes on with
//     the rest. It is given no index entries, so no pass reads it.
//   - A run that was not terminal, and a plan nobody has decided, are never
//     left: each is ended by its event and row, else by one write alone (the
//     row for a run, the reject event for a plan), and if neither is accepted
//     the sweep returns the error, the hook fails and the boot does not serve.
//   - The dispatch queue and the kind, state and done indexes are then
//     reconciled from the rows (taskstore.ReconcileIndexes): an archive's
//     index entries are not evidence of anything, and a thousand forged
//     top-priority queue entries would fill a dispatch pass and starve the
//     runs behind them.
//
// The classification reads only the stored Origin and Actor, which are
// evidence of what a run was, never a grant. It does not look at the kind
// (a kind the build no longer registers, or a module that is disabled, is
// swept too) and it does not call OnTerminal: the notification layer is not
// built when P4d runs the hooks.
//
// It returns the counts the restore result and the activity log carry:
// CountRunsDropped and CountRunsInterrupted, each with a per-kind family
// ("<family>.<kind>", only for a kind that parses), CountPlansRetired,
// CountRunsUndecodable and the index counts, each only when not zero.
//
// It is idempotent: a second call over the same store finds nothing to end and
// ends nothing more. That is what makes it safe as a restore hook, which a crash
// before the restore's completion record runs again. With a RunKey it also
// reports what the first call did: each run's batch carries a tally record under
// the key, the reconcile's commits carry theirs, and the counts returned are read
// back from those records. The rows left alone (CountRunsUndecodable) are not
// tallied: nothing changed them, so every call counts them afresh.
//
// Every run is its own batch and no two workers share a run: a run row's key
// is run/<id> with exactly two segments (taskstore.ParseRunKey), so the IDs are
// distinct because the keys are, and the workers write disjoint rows (CLAUDE.md,
// "partition the work into disjoint sets"). The walk reads every run row, terminal history
// included, which is why it is a bounded worker pool. The reconcile that follows
// is one sequential pass over four key families: it needs every worker's answer
// first and is bounded by the key count, not by per-run work.
func SweepRestoredRuns(ctx context.Context, d RestoreSweepDeps) (map[string]int, error) {
	if d.Runs == nil || d.Store == nil {
		return nil, errors.New("executor: restore sweep needs Runs and Store")
	}
	log := d.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	var (
		mu     sync.Mutex
		counts = map[string]int{}
	)
	add := func(family string, kind tasks.Kind) {
		mu.Lock()
		defer mu.Unlock()
		countInto(counts, family, kind)
	}
	if d.RunKey != "" {
		if err := d.pruneOtherTallies(ctx); err != nil {
			return nil, fmt.Errorf("executor: restore sweep: %w", err)
		}
	}
	// The run rows, found by their keys alone. A run row's key is run/<id> and
	// nothing else: ParseRunKey takes exactly those, so a key an archive carries
	// at any other depth (run/<id>/<id>, which names a live run as its last
	// segment, or run/<x>/<id> with no row of that name) is never read as a run
	// to sweep. Each such key is counted and logged, and left where it is.
	var ids []string
	for key, err := range d.Store.Keys(ctx, taskstore.RunPrefix()) {
		if err != nil {
			return nil, fmt.Errorf("executor: restore sweep: list the run rows: %w", err)
		}
		id, perr := taskstore.ParseRunKey(key)
		if perr != nil {
			log.Warn("a key under the run rows that is not a run row's key was left as it is by the restore sweep", "key", string(key), "err", perr)
			add(CountRunsUndecodable, "")
			continue
		}
		ids = append(ids, id)
	}
	results := make([]sweptRun, len(ids)) // one slot per worker's run: no two share one
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i, id := range ids {
		g.Go(func() error {
			out, err := sweepOne(gctx, d, tasks.RunID(id), now)
			if err != nil {
				return fmt.Errorf("executor: restore sweep: run %s: %w", id, err)
			}
			results[i] = out
			switch out.action {
			case outUnreadable:
				log.Warn("a run row that cannot be read or rewritten was left as it is by the restore sweep", "run", id, "why", out.why)
				add(CountRunsUndecodable, "")
			case outEnded:
				if out.system {
					add(CountRunsDropped, tasks.Kind(out.idx.Kind))
				} else {
					add(CountRunsInterrupted, tasks.Kind(out.idx.Kind))
				}
				log.Info("a restored run was ended by the restore sweep", "run", id, "kind", out.idx.Kind,
					"was", string(out.was), "reason", out.reason)
				if out.noEvent {
					log.Warn("a restored run was ended without its restore event: its event pages do not read", "run", id)
					add(CountRunsEndedNoEvent, "")
				}
			case outRetired:
				add(CountPlansRetired, tasks.Kind(out.idx.Kind))
				log.Info("a restored plan was made unapprovable by the restore sweep", "run", id, "kind", out.idx.Kind)
				if out.eventOnly {
					log.Warn("a restored plan was retired by its reject event alone: the store refuses to rewrite its row, so its listing reason is the archive's", "run", id)
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	want := make(map[string]taskstore.RunIndex, len(ids))
	for _, r := range results {
		if r.action == outKept || r.action == outEnded || r.action == outRetired {
			want[r.idx.ID] = r.idx
		}
	}
	tally, err := d.reconcileTally(ctx)
	if err != nil {
		return nil, fmt.Errorf("executor: restore sweep: %w", err)
	}
	fixed, err := d.Store.ReconcileIndexes(ctx, want, tally)
	if err != nil {
		return nil, fmt.Errorf("executor: restore sweep: %w", err)
	}
	if fixed.Removed > 0 {
		log.Warn("the restore sweep removed index entries no run row justifies", "removed", fixed.Removed)
	}
	if fixed.Added > 0 {
		log.Warn("the restore sweep wrote index entries a run row derives and the store lacked", "added", fixed.Added)
	}
	if d.RunKey == "" {
		if fixed.Removed > 0 {
			counts[CountIndexRemoved] = fixed.Removed
		}
		if fixed.Added > 0 {
			counts[CountIndexAdded] = fixed.Added
		}
		return counts, nil
	}
	// The totals come from the tally, which this call's batches and every earlier
	// call's under the same key wrote: a call that found nothing left to do
	// reports what the first one did. The rows left alone changed nothing, so
	// nothing of them was tallied and this call's own count stands.
	report, err := d.readTally(ctx)
	if err != nil {
		return nil, fmt.Errorf("executor: restore sweep: %w", err)
	}
	if n := counts[CountRunsUndecodable]; n > 0 {
		report[CountRunsUndecodable] = n
	}
	return report, nil
}

// sweepAction is what sweepOne did to one run row.
type sweepAction uint8

const (
	outGone       sweepAction = iota // no row at the key
	outUnreadable                    // the row cannot be read: left as it is
	outKept                          // a terminal run (or a decided plan): untouched
	outEnded                         // a run that was not terminal, now interrupted_dropped
	outRetired                       // an undecided plan whose approval was ended
)

// sweptRun is what the sweep did to one run.
type sweptRun struct {
	action sweepAction
	// idx is the run as it stands after the sweep: the keys its indexes derive.
	idx    taskstore.RunIndex
	was    tasks.RunState
	system bool
	reason string
	why    string // outUnreadable: what is wrong with the row
	// noEvent: outEnded by the row write alone, because the run's event pages
	// could not be read to extend them.
	noEvent bool
	// eventOnly: outRetired by the reject event alone, because the store refused
	// to rewrite the plan's row.
	eventOnly bool
}

// indexOf is tasks' runIndex (tasks/native.go): the keys a run row derives. A
// test pins that a run the real store wrote needs no reconcile, which is what
// keeps the two from drifting.
func indexOf(r tasks.RunRecord) taskstore.RunIndex {
	return taskstore.RunIndex{
		ID:       string(r.ID),
		Kind:     string(r.Kind),
		State:    string(r.State),
		Queued:   r.State == tasks.StateQueued,
		Priority: uint8(r.Priority),
		Enqueued: r.Created,
		Terminal: r.State.Terminal(),
		Finished: r.Finished,
	}
}

// sweepOne ends the run id when it is not terminal, retires it when it is an
// undecided plan, and otherwise leaves it; it returns what it did and the keys
// the run's indexes derive afterwards. The read, the Transition and the event
// are one synced batch, retried on a storage conflict from a fresh read.
func sweepOne(ctx context.Context, d RestoreSweepDeps, id tasks.RunID, now func() time.Time) (sweptRun, error) {
	var out sweptRun
	err := storage.RetryOnConflict(ctx, retryAttempts, func(ctx context.Context) (err error) {
		out = sweptRun{}
		cur, err := d.Runs.Get(ctx, id)
		switch {
		case errors.Is(err, tasks.ErrRunNotFound):
			out.action = outGone // deleted between the listing and the read, or not at its own key
			return nil
		case errors.Is(err, tasks.ErrRunMalformed):
			out = sweptRun{action: outUnreadable, why: err.Error()}
			return nil
		case err != nil:
			return err
		}
		if !cur.State.Terminal() {
			// A run that was in flight must leave the sweep unable to run or to be
			// served as live. endRun ends it with its event or, when the event
			// cannot be staged, by the row write alone; if neither write is
			// accepted the error is the sweep's, the hook fails and the boot does
			// not serve. There is no counted-and-left path for it.
			return endRun(ctx, d, cur, now, &out)
		}
		retire, err := undecidedPlan(ctx, d.Runs, cur)
		if errors.Is(err, tasks.ErrRunMalformed) {
			// The plan's event pages do not decode, so whether it was decided cannot
			// be read. Nothing is lost by leaving it: the approval reads the same
			// pages first (executor.undecided returns the read error), so the
			// executor's own code refuses it, and the row is counted and named.
			out = sweptRun{action: outUnreadable, why: err.Error()}
			return nil
		}
		if err != nil {
			return err
		}
		if !retire {
			out = sweptRun{action: outKept, idx: indexOf(cur)}
			return nil
		}
		// A plan nobody has decided is approvable by its state. Retiring it is
		// what makes it inert, so a refusal of the retirement, like any other
		// error, is the sweep's: the hook fails and the boot does not serve. There
		// is no counted-and-left path for it.
		return retirePlan(ctx, d, cur, now, &out)
	})
	return out, err
}

// undecidedPlan reports whether cur is a plan nobody has decided: a succeeded
// Preview run with neither an approve nor a reject event.
func undecidedPlan(ctx context.Context, runs tasks.RunStore, cur tasks.RunRecord) (bool, error) {
	if cur.Mode != tasks.ModePreview || cur.State != tasks.StateSucceeded {
		return false, nil
	}
	_, decided, err := planVerdict(ctx, runs, cur.ID)
	return !decided, err
}

// stageMove stages next as the run's record and ev as its next event, under
// the CAS on the state, attempt and fence epoch cur was read with, and commits
// the batch synced.
func stageMove(ctx context.Context, d RestoreSweepDeps, cur, next tasks.RunRecord, ev tasks.RunEvent, rec tallyRun) (err error) {
	b := d.Store.NewBatch()
	if b == nil {
		return errors.New("NewBatch returned a nil batch")
	}
	defer func() { err = errors.Join(err, b.Close()) }() // idempotent; a no-op after Commit
	seq, err := freeEventSeq(ctx, d.Runs, cur.ID, cur.Seq.Event+1)
	if err != nil {
		return err
	}
	next.FinishOnly = false
	next.Seq.Event = seq
	ev.From, ev.To, ev.Attempt, ev.FenceEpoch = cur.State, next.State, cur.Attempt, cur.FenceEpoch
	want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
	if err := d.Runs.Transition(ctx, b, cur.ID, want, next); err != nil {
		return err
	}
	if err := d.Runs.AppendEvent(ctx, b, cur.ID, seq, ev); err != nil {
		return err
	}
	if err := d.stageTally(b, cur.ID, rec); err != nil {
		return err
	}
	return b.Commit(ctx, storage.Sync)
}

// freeEventSeq is the sequence number the sweep's event goes at: want (the
// run's counter plus one) when no event of the run sits at or after it, else
// one past the run's last event. An event page is written blind (no guard key
// covers it), so a row whose counter is behind its events, which a forged or
// damaged archive can carry, would have the sweep's event overwrite one the run
// already had; the events are the history, so the counter is the one that
// moves. Nothing else writes the run's events while the restore hooks run.
func freeEventSeq(ctx context.Context, runs tasks.RunStore, id tasks.RunID, want uint64) (uint64, error) {
	q := tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}
	if want > 0 {
		q.After = strconv.FormatUint(want-1, 10)
	}
	last, found := uint64(0), false
	for {
		n := 0
		for p, err := range runs.Pages(ctx, id, q) {
			if err != nil {
				return 0, err
			}
			n++
			q.After, last, found = p.Key, p.Seq, true
		}
		if n < 1000 {
			break
		}
	}
	if found {
		return last + 1, nil
	}
	return want, nil
}

// stageRowOnly stages next as the run's record alone, under the same CAS, and
// commits synced. The event counter stays where it was: no event is written.
func stageRowOnly(ctx context.Context, d RestoreSweepDeps, cur, next tasks.RunRecord, rec tallyRun) (err error) {
	b := d.Store.NewBatch()
	if b == nil {
		return errors.New("NewBatch returned a nil batch")
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	next.FinishOnly = false
	want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
	if err := d.Runs.Transition(ctx, b, cur.ID, want, next); err != nil {
		return err
	}
	if err := d.stageTally(b, cur.ID, rec); err != nil {
		return err
	}
	return b.Commit(ctx, storage.Sync)
}

// endRun ends the run that is not terminal.
func endRun(ctx context.Context, d RestoreSweepDeps, cur tasks.RunRecord, now func() time.Time, out *sweptRun) error {
	// A route-started run (route:<name>) is a person's, like one with no origin.
	system := (cur.Origin != "" && !strings.HasPrefix(cur.Origin, recordedRoute)) || cur.Actor.System != ""
	reason := ReasonRestoreInterrupted
	if system {
		reason = ReasonRestoreDropped
	}
	at := now()
	next := cur
	next.State, next.Reason, next.Finished = tasks.StateInterruptedDropped, reason, at
	noEvent := false
	rec := tallyRun{Action: tallyEnded, Kind: string(cur.Kind), System: system}
	err := stageMove(ctx, d, cur, next, tasks.RunEvent{Event: "restore", Reason: reason, At: at}, rec)
	if errors.Is(err, tasks.ErrRunMalformed) {
		// The run's event pages do not read (an archive can carry any bytes there),
		// so its history cannot be extended. Ending it is the point, and it is
		// guarded by the row's compare-and-set alone: write the row.
		noEvent = true
		rec.NoEvent = true
		err = stageRowOnly(ctx, d, cur, next, rec)
	}
	if err != nil {
		return err
	}
	*out = sweptRun{action: outEnded, idx: indexOf(next), was: cur.State, system: system, reason: reason, noEvent: noEvent}
	return nil
}

// retirePlan ends the approvability of the undecided plan cur: a reject event
// (the decision the executor's undecided refuses) carrying ReasonRestorePlanDropped,
// and the same text as the run's listing reason. Its state stays succeeded.
func retirePlan(ctx context.Context, d RestoreSweepDeps, cur tasks.RunRecord, now func() time.Time, out *sweptRun) error {
	next := cur
	next.Reason = ReasonRestorePlanDropped
	rec := tallyRun{Action: tallyRetired, Kind: string(cur.Kind)}
	ev := tasks.RunEvent{Event: eventReject, Reason: ReasonRestorePlanDropped, At: now()}
	eventOnly := false
	err := stageMove(ctx, d, cur, next, ev, rec)
	if errors.Is(err, tasks.ErrRunMalformed) {
		// The store's record validation refuses the row (a terminal run with no
		// finish time, which an archive can carry), so it cannot be rewritten. What
		// ends the plan's approvability is the reject event, which is written on its
		// own page and not under the row's compare-and-set: write that alone. The
		// listing reason stays as it was. If this write is refused as well, the error
		// is the sweep's and the boot does not serve.
		eventOnly = true
		err = stageEventOnly(ctx, d, cur, ev, rec)
	}
	if err != nil {
		return err
	}
	if eventOnly {
		next = cur // the row is as the archive had it, so it derives the keys it had
	}
	*out = sweptRun{action: outRetired, idx: indexOf(next), was: cur.State, reason: ReasonRestorePlanDropped, eventOnly: eventOnly}
	return nil
}

// stageEventOnly stages ev as the run's next event alone: the row is not
// written. The event goes where freeEventSeq says, and the tally is staged with
// it, in one synced batch.
func stageEventOnly(ctx context.Context, d RestoreSweepDeps, cur tasks.RunRecord, ev tasks.RunEvent, rec tallyRun) (err error) {
	b := d.Store.NewBatch()
	if b == nil {
		return errors.New("NewBatch returned a nil batch")
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	seq, err := freeEventSeq(ctx, d.Runs, cur.ID, cur.Seq.Event+1)
	if err != nil {
		return err
	}
	ev.From, ev.To, ev.Attempt, ev.FenceEpoch = cur.State, cur.State, cur.Attempt, cur.FenceEpoch
	if err := d.Runs.AppendEvent(ctx, b, cur.ID, seq, ev); err != nil {
		return err
	}
	if err := d.stageTally(b, cur.ID, rec); err != nil {
		return err
	}
	return b.Commit(ctx, storage.Sync)
}
