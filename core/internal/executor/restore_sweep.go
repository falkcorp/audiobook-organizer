// file: core/internal/executor/restore_sweep.go
// version: 0.1.0
// guid: 5b0e7c34-9a1d-4e62-8f3b-c4d7a2e91f06
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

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
)

// The count families SweepRestoredRuns returns. The per-kind families are the
// family name, a dot and the kind.
const (
	CountRunsDropped     = "tasks_dropped_by_restore"
	CountRunsInterrupted = "tasks_interrupted_by_restore"
	CountRunsUndecodable = "tasks_undecodable_by_restore"
)

// RestoreSweepDeps is what the restore hook hands SweepRestoredRuns: the native
// stores over c/tasks/ and nothing of the executor, which does not exist yet
// when P4d runs the hooks.
type RestoreSweepDeps struct {
	// Runs is the run store; every transition goes through its Transition and
	// AppendEvent, the same CAS path the executor's own moves take.
	Runs tasks.RunStore
	// IDs yields the ID of every run ROW (the run/ family), not of an index
	// entry: an archive's state and queue indexes are as forgeable as its
	// fields, and a row an index does not name would never be seen by
	// Unfinished.
	IDs func(ctx context.Context) iter.Seq2[string, error]
	// NewBatch opens an indexed batch over c/tasks/.
	NewBatch func() *storage.Batch
	// Now stamps Finished and the event; nil is the wall clock.
	Now func() time.Time
	// Log reports what the sweep did; nil discards.
	Log *slog.Logger
}

// SweepRestoredRuns is the record-level answer to a restore (F5-18 promise 32):
// every run that is not in a terminal state is ended, whatever it was doing.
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
//
// The classification reads only the stored Origin and Actor, which are
// evidence of what a run was, never a grant. It does not look at the kind
// (a kind the build no longer registers, or a module that is disabled, is
// swept too) and it does not call OnTerminal: the notification layer is not
// built when P4d runs the hooks.
//
// It returns the counts the restore result and the activity log carry:
// CountRunsDropped and CountRunsInterrupted, each with a per-kind family
// ("<family>.<kind>"), and CountRunsUndecodable for a run row that cannot be
// read (it is left as it is, hidden as it always was, and named in the log).
//
// It is idempotent: a second call over the same store finds nothing to end and
// returns no counts. That is what makes it safe as a restore hook, which a
// crash before the restore's completion record runs again.
//
// Every run is its own batch and no two workers share a run: the IDs are
// distinct, so the workers write disjoint rows (CLAUDE.md, "partition the work
// into disjoint sets"). The walk reads every run row, terminal history
// included, which is why it is a bounded worker pool.
func SweepRestoredRuns(ctx context.Context, d RestoreSweepDeps) (map[string]int, error) {
	if d.Runs == nil || d.IDs == nil || d.NewBatch == nil {
		return nil, errors.New("executor: restore sweep needs Runs, IDs and NewBatch")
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
		counts[family]++
		if kind != "" {
			counts[family+"."+string(kind)]++
		}
	}
	var ids []string
	for id, err := range d.IDs(ctx) {
		if err != nil {
			return nil, fmt.Errorf("executor: restore sweep: list the run rows: %w", err)
		}
		ids = append(ids, id)
	}
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for _, id := range ids {
		g.Go(func() error {
			ended, err := sweepOne(ctx, d, tasks.RunID(id), now)
			switch {
			case errors.Is(err, tasks.ErrRunNotFound):
				return nil // deleted between the listing and the read
			case err != nil && isUndecodable(err):
				log.Warn("a run row that cannot be read was left as it is by the restore sweep", "run", id, "err", err)
				add(CountRunsUndecodable, "")
				return nil
			case err != nil:
				return fmt.Errorf("executor: restore sweep: run %s: %w", id, err)
			case ended == nil:
				return nil
			}
			if ended.system {
				add(CountRunsDropped, ended.kind)
			} else {
				add(CountRunsInterrupted, ended.kind)
			}
			log.Info("a restored run was ended by the restore sweep", "run", id, "kind", string(ended.kind),
				"was", string(ended.was), "reason", ended.reason)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return counts, nil
}

// sweptRun is one run the sweep ended.
type sweptRun struct {
	kind   tasks.Kind
	was    tasks.RunState
	system bool
	reason string
}

// undecodableRunText is the text tasks' decodeRun puts in the error of a run
// row the codec cannot read (tasks/native.go). The package has no sentinel for
// it (tasks is frozen API), and the sweep must tell a bad row, which it names
// and leaves, from a storage failure, which stops it: TestSweepRestoredRuns_
// AnUndecodableRowIsCountedNotFatal pins the text.
const undecodableRunText = "undecodable run record"

// isUndecodable reports whether err is a stored row the codec could not read.
func isUndecodable(err error) bool {
	return strings.Contains(err.Error(), undecodableRunText)
}

// sweepOne ends the run id when it is not terminal and returns what it did; nil
// when the run is already terminal. The read, the Transition and the event are
// one synced batch, retried on a storage conflict from a fresh read.
func sweepOne(ctx context.Context, d RestoreSweepDeps, id tasks.RunID, now func() time.Time) (*sweptRun, error) {
	var out *sweptRun
	err := storage.RetryOnConflict(ctx, retryAttempts, func(ctx context.Context) (err error) {
		out = nil
		cur, err := d.Runs.Get(ctx, id)
		if err != nil {
			return err
		}
		if cur.State.Terminal() {
			return nil
		}
		b := d.NewBatch()
		if b == nil {
			return errors.New("NewBatch returned a nil batch")
		}
		defer func() { err = errors.Join(err, b.Close()) }() // idempotent; a no-op after Commit
		system := cur.Origin != "" || cur.Actor.System != ""
		reason := ReasonRestoreInterrupted
		if system {
			reason = ReasonRestoreDropped
		}
		at := now()
		next := cur
		next.State, next.Reason, next.Finished = tasks.StateInterruptedDropped, reason, at
		next.FinishOnly = false
		next.Seq.Event = cur.Seq.Event + 1
		ev := tasks.RunEvent{
			From: cur.State, To: next.State, Event: "restore", Reason: reason,
			Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch, At: at,
		}
		want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
		if err := d.Runs.Transition(ctx, b, id, want, next); err != nil {
			return err
		}
		if err := d.Runs.AppendEvent(ctx, b, id, cur.Seq.Event+1, ev); err != nil {
			return err
		}
		if err := b.Commit(ctx, storage.Sync); err != nil {
			return err
		}
		out = &sweptRun{kind: cur.Kind, was: cur.State, system: system, reason: reason}
		return nil
	})
	return out, err
}
