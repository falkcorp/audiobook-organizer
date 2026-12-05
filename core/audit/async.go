// file: core/audit/async.go
// version: 1.0.2
// guid: 9cae4d73-00cd-4cab-8d23-e3d19b224b56
// last-edited: 2026-11-10

package audit

import (
	"context"
	"time"

	"github.com/falkcorp/mediacore/entity"
)

const (
	// drainBudget bounds the shutdown drain only when nobody gave it a
	// deadline: the writer's start context ended (no caller to ask), or Stop's
	// context carries no deadline. A Stop context with a deadline is the one
	// bound, so the kernel, which owns the shutdown budget, is not capped a
	// second time by a number it cannot see (05-rbac §5 item 7, 05-health
	// §5H.4). What is left after the bound is counted as dropped.
	drainBudget = 5 * time.Second

	// lossRecordBudget is the longest the writer spends writing the one
	// records-lost record after a drain that dropped. It is carved from the end
	// of the drain's own bound (a quarter of it at most), so writing the record
	// never pushes Stop past its deadline.
	lossRecordBudget = 500 * time.Millisecond

	// StopExitWait is how long Shutdown keeps waiting for the writer to exit
	// after its context ended, so the report it returns is final and not a
	// race with the writer's last act. It covers a loss write that was already
	// in flight when the context ended (the writer starts none after that; see
	// reportLoss) and a little more: past it the writer is stuck in a sink that
	// ignores its context, and the report says it has not settled.
	//
	// It is time Shutdown can spend AFTER its context's deadline (a real
	// store's Sync commit ignores its context once started), so a caller that
	// owns a shutdown budget must leave it out of the context it hands over:
	// the kernel's auditGrant does. Exported for that reason.
	StopExitWait = lossRecordBudget + 250*time.Millisecond

	// actionRecordsLost is the action of the record a shutdown that dropped
	// leaves behind (05-rbac §7.1).
	actionRecordsLost = "core.audit.records_lost"
)

// StopReport is what a stop cost the log, in events (a fold of n denials is
// n). Dropped counts the events the stop lost: batches the drain could not
// write and what its bound left unwritten (a store that never started counts
// its queue). DroppedTotal is the sum the records-lost record's dropped_total
// carries: Dropped plus the queue-full, build-refused and failed-batch losses
// of the running store, and nothing else (the emits after the writer stopped
// are PostStopEmits's, and audit_dropped_total, which counts every cause,
// includes them). Settled is false when the writer had not exited by the time
// Shutdown returned: Dropped is then a lower bound.
type StopReport struct {
	Dropped      int
	DroppedTotal uint64
	Settled      bool
}

// sink persists the async writer's batches. It assigns each record its Seq,
// in order, and writes the records and their index rows together or not at
// all. storeSink is the store's; the tests that run the writer under
// testing/synctest, where Pebble's own goroutines could never be durably
// blocked, supply an in-memory one.
type sink interface {
	write(ctx context.Context, recs []Record) error
}

// Emit queues e for the writer and returns at once (05-rbac §7.3). It never
// blocks: a full queue, a stopped store or an event that fails the action or
// outcome rules drops the event and counts it in audit_dropped_total
// (fail-open: availability under a credential-stuffing burst beats
// completeness; the throttle and the access log still see it). The writer
// takes the seq, so Emit never waits on a sequence lease.
func (s *Store) Emit(ctx context.Context, e Event) {
	rec, err := s.build(ctx, e)
	if err != nil {
		s.ctr.drop(dropBuildRefused, 1)
		s.log.WarnContext(ctx, "audit: event refused and dropped", "action", e.Action, "err", err)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state == stateStopped {
		s.ctr.drop(dropAfterStop, 1)
		return
	}
	select {
	case s.q <- rec:
	default:
		s.ctr.drop(dropQueueFull, 1)
	}
}

// PostStopEmits is how many events Emit refused because the writer had
// already stopped. They are in no record (the writer's last act is over), only
// in audit_dropped_total; the kernel logs this count once at the end of its
// stop (AUDIT-POST-STOP-EMITS-DURABLE is the work to persist it).
func (s *Store) PostStopEmits() uint64 { return s.ctr.byCause[dropAfterStop].Load() }

// Start launches the one async writer goroutine (05-rbac §5 item 7). It runs
// until Stop, or until ctx ends (the app context), which stops it as Stop
// would: the queue is drained, bounded by drainBudget. A store starts once.
func (s *Store) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case stateRunning:
		return ErrStarted
	case stateStopped:
		return ErrStopped
	}
	s.state = stateRunning
	s.ran = true
	go s.run(ctx)
	return nil
}

// Stop ends the writer; it is Shutdown without the report.
func (s *Store) Stop(ctx context.Context) error {
	_, err := s.Shutdown(ctx)
	return err
}

// Shutdown ends the writer: no later Emit is queued, the queue is drained and
// written, and what is left is counted as dropped. The drain is bounded by
// ctx's deadline (minus a slice kept for the records-lost record), so the
// caller that owns the shutdown budget is the one bound; with no deadline it
// is bounded by drainBudget. It returns when the writer has exited, or when
// ctx ends first (the writer then abandons what it has not written and exits
// on its own; Shutdown waits up to StopExitWait for that, then returns
// ctx.Err()). A store that never started counts its queue as dropped.
// Shutdown may be called again; it waits for the same exit and reports the
// same stop.
func (s *Store) Shutdown(ctx context.Context) (StopReport, error) {
	s.mu.Lock()
	first := s.state != stateStopped
	ran := s.ran
	s.state = stateStopped
	s.mu.Unlock()
	if !ran {
		if first {
			var queued []Record
			for len(s.q) > 0 {
				queued = append(queued, <-s.q)
			}
			s.ctr.drop(dropAtStop, eventsOf(queued))
		}
		return s.report(true), nil
	}
	s.stopOnce.Do(func() {
		if d, ok := ctx.Deadline(); ok {
			// The bound is computed here, once, and the drain reuses it:
			// computed again when the drain starts, after a write that was in
			// flight at the stop, it would see a nearer deadline and cut the
			// records-lost slice to a quarter of what the first computation
			// kept (125 ms instead of 500 ms with a 20 s grant).
			s.stopBy = d
			s.batchEnd, s.lossSlice = drainBoundOf(d, time.Now())
			// A write already in flight (the writer was inside one when the
			// stop came) runs under abandonCtx, not the drain's: ending that
			// context at the batches' bound is what lets the writer move on
			// to the drain's drop count and the loss record, inside d.
			s.cut = time.AfterFunc(max(time.Until(s.batchEnd), 0), s.abandonCancel)
		}
		close(s.stop)
	})
	select {
	case <-s.done:
		s.abandonCancel()
		return s.report(true), nil
	case <-ctx.Done():
		// Before anything that lets the writer move on: from here the caller
		// owns the storage, and the writer starts no write of its own.
		s.lossCancel()
		s.abandonCancel()
		wait := time.NewTimer(StopExitWait)
		defer wait.Stop()
		select {
		case <-s.done:
			return s.report(true), ctx.Err()
		case <-wait.C:
			rep := s.report(false)
			s.log.Error("audit: the writer had not exited when its stop was abandoned; records it holds are lost",
				"dropped_at_stop_so_far", rep.Dropped, "dropped_total", rep.DroppedTotal)
			return rep, ctx.Err()
		}
	}
}

// stopRequested reports whether a stop has been asked for: a batch lost from
// then on, even one the run loop was still writing, is the stop's loss.
func (s *Store) stopRequested() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// report is the stop's cost so far.
func (s *Store) report(settled bool) StopReport {
	return StopReport{Dropped: int(s.ctr.byCause[dropAtStop].Load()), DroppedTotal: s.ctr.lossParts().total(), Settled: settled}
}

// requestStop is what the writer does when Start's context ends: the same as
// Stop's first half.
func (s *Store) requestStop() {
	s.mu.Lock()
	s.state = stateStopped
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stop) })
}

// run is the writer goroutine.
func (s *Store) run(startCtx context.Context) {
	defer close(s.done)
	defer s.abandonCancel()
	defer s.lossCancel()
	defer func() {
		if s.cut != nil {
			s.cut.Stop()
		}
	}()
	w := &writer{s: s, folds: map[foldKey]*fold{}}
	defer w.stopTimers()
	for {
		select {
		case rec := <-s.q:
			w.accept(s.abandonCtx, rec)
		case <-w.batchC():
			w.batchOn = false
			w.flush(s.abandonCtx)
		case <-w.foldC():
			w.foldOn = false
			w.expire()
		case <-s.stop:
			w.drain()
			return
		case <-startCtx.Done():
			s.requestStop()
			w.drain()
			return
		}
		w.rearm()
	}
}

// foldKey is what makes two denials identical: 05-rbac §7.3's actor, route,
// permission, outcome, target and reason, with the actor as user, credential
// and address (so anonymous callers are told apart) and the action beside
// them (a login denial and a role denial never fold). Target is in the key
// because a route is a pattern: without it a caller walking many targets
// through one route inside the window would show only the first.
type foldKey struct {
	action, userID, credential, addr, route, permission, reason string
	target                                                      entity.Ref
	outcome                                                     Outcome
}

func foldKeyOf(r Record) foldKey {
	return foldKey{
		action: r.Action, userID: r.Actor.UserID, credential: r.Actor.CredentialID, addr: r.Actor.ClientAddr,
		route: r.Route, permission: r.Permission, reason: r.Reason, target: r.Target, outcome: r.Outcome,
	}
}

// fold is a run of identical denials held until its window ends.
type fold struct {
	rec      Record // the first one's
	n        uint32
	deadline time.Time
}

// writer is the writer goroutine's state; only that goroutine touches it.
type writer struct {
	s     *Store
	ready []Record // finished records not yet written
	folds map[foldKey]*fold
	foldQ []*fold // the open folds, oldest first: one window, so deadline order

	batchT, foldT   *time.Timer
	batchOn, foldOn bool
	draining        bool // the shutdown drain is running
}

func (w *writer) batchC() <-chan time.Time {
	if w.batchOn {
		return w.batchT.C
	}
	return nil
}

func (w *writer) foldC() <-chan time.Time {
	if w.foldOn {
		return w.foldT.C
	}
	return nil
}

func (w *writer) stopTimers() {
	if w.batchT != nil {
		w.batchT.Stop()
	}
	if w.foldT != nil {
		w.foldT.Stop()
	}
}

// accept takes one queued record: a denial joins its open fold, or opens one;
// anything else is ready to write.
func (w *writer) accept(ctx context.Context, rec Record) {
	s := w.s
	if rec.Outcome == Denied && s.opts.CoalesceWindow > 0 {
		w.expire()
		k := foldKeyOf(rec)
		if f, ok := w.folds[k]; ok {
			f.n++
			return
		}
		// The open folds are bounded by AsyncBuffer, so memory stays bounded
		// whatever the cardinality of the keys (a flood of distinct addresses,
		// credentials or routes): at the cap the oldest fold ends early and is
		// written as it stands. That loses no record; it only folds fewer
		// denials into it.
		for len(w.foldQ) >= s.opts.AsyncBuffer {
			oldest := w.foldQ[0]
			w.foldQ[0] = nil
			w.foldQ = w.foldQ[1:]
			w.finish(oldest)
		}
		f := &fold{rec: rec, n: 1, deadline: rec.Time.Add(s.opts.CoalesceWindow)}
		w.folds[k] = f
		w.foldQ = append(w.foldQ, f)
		if len(w.ready) >= s.opts.BatchMax {
			w.flush(ctx)
		}
		return
	}
	w.ready = append(w.ready, rec)
	if len(w.ready) >= s.opts.BatchMax {
		w.flush(ctx)
	}
}

// expire finishes every fold whose window has ended: one record carrying how
// many denials it stands for.
func (w *writer) expire() {
	now := w.s.now()
	for len(w.foldQ) > 0 && !w.foldQ[0].deadline.After(now) {
		w.finish(w.foldQ[0])
		w.foldQ = w.foldQ[1:]
	}
}

// finish moves a fold into the ready list. Coalesced is set only when denials
// were folded (n > 1); a lone denial is an ordinary record.
func (w *writer) finish(f *fold) {
	rec := f.rec
	if f.n > 1 {
		rec.Coalesced = f.n
	}
	if w.folds[foldKeyOf(rec)] == f {
		delete(w.folds, foldKeyOf(rec))
	}
	w.ready = append(w.ready, rec)
}

// rearm sets the two timers from the state: the batch timer runs while
// records wait, the fold timer until the oldest open fold ends.
func (w *writer) rearm() {
	s := w.s
	if len(w.ready) > 0 && !w.batchOn {
		w.batchOn = true
		if w.batchT == nil {
			w.batchT = time.NewTimer(s.opts.BatchWait)
		} else {
			w.batchT.Reset(s.opts.BatchWait)
		}
	}
	if len(w.foldQ) == 0 {
		if w.foldOn {
			w.foldT.Stop()
			w.foldOn = false
		}
		return
	}
	d := max(w.foldQ[0].deadline.Sub(s.now()), 0)
	w.foldOn = true
	if w.foldT == nil {
		w.foldT = time.NewTimer(d)
	} else {
		w.foldT.Reset(d)
	}
}

// flush writes the ready records in batches of at most BatchMax. A batch that
// fails is lost, not retried: the failure is counted and logged, and the
// events in it are counted as dropped (fail-open, §8).
func (w *writer) flush(ctx context.Context) {
	if w.batchOn {
		w.batchT.Stop()
		w.batchOn = false
	}
	recs := w.ready
	w.ready = nil
	for len(recs) > 0 {
		n := min(len(recs), w.s.opts.BatchMax)
		w.write(ctx, recs[:n])
		recs = recs[n:]
	}
}

// write sends one batch to the sink and counts the outcome.
func (w *writer) write(ctx context.Context, recs []Record) {
	s := w.s
	if err := s.sink.write(ctx, recs); err != nil {
		s.ctr.writeError(pathAsync)
		if w.draining || s.stopRequested() {
			s.ctr.drop(dropAtStop, eventsOf(recs))
		} else {
			s.ctr.drop(dropBatchFailed, eventsOf(recs))
		}
		s.log.WarnContext(ctx, "audit: async batch lost", "records", len(recs), "err", err)
		return
	}
	for _, r := range recs {
		s.ctr.record(r)
	}
}

// drain is the writer's last act: everything queued is taken (denials still
// fold), every open fold is finished whatever its window, and all of it is
// written, within the bound (drainBound). What the bound or an abandoned
// Stop leaves is counted as dropped, once, as dropAtStop, and a drain that
// dropped ends with one ERROR line carrying the count and one records-lost
// record, written inside the slice the bound kept for it.
func (w *writer) drain() {
	s := w.s
	w.draining = true
	batchEnd, loss := w.drainBound(time.Now())
	ctx, cancel := context.WithDeadline(s.abandonCtx, batchEnd)
	defer cancel()
	for done := false; !done; {
		select {
		case rec := <-s.q:
			w.accept(ctx, rec)
		default:
			done = true
		}
	}
	for _, f := range w.foldQ {
		w.finish(f)
	}
	w.foldQ = nil
	recs := w.ready
	w.ready = nil
	for len(recs) > 0 {
		if ctx.Err() != nil {
			s.ctr.drop(dropAtStop, eventsOf(recs))
			break
		}
		n := min(len(recs), s.opts.BatchMax)
		w.write(ctx, recs[:n])
		recs = recs[n:]
	}
	if s.ctr.byCause[dropAtStop].Load() > 0 {
		w.reportLoss(batchEnd.Add(loss), loss)
	}
}

// drainBound is where the drain's batches must end and how long the loss
// record then gets. The bound is the Stop context's deadline when it had one,
// else now + drainBudget; the loss slice is the lesser of lossRecordBudget and
// a quarter of what the bound leaves, taken from its end, so the whole drain
// ends by the bound. A bound already passed leaves no slice.
//
// With a Stop deadline the answer is the one Shutdown computed when it asked
// for the stop (batchEnd, lossSlice), never a second one from now: a drain that
// starts late, because a write was in flight, must not shrink the slice.
// Without one (no caller, or a Stop context with no deadline) there is no such
// instant to hold the drain to, and the bound is drainBudget from now.
func (w *writer) drainBound(now time.Time) (batchEnd time.Time, loss time.Duration) {
	if w.s.stopBy.IsZero() {
		return drainBoundOf(time.Time{}, now)
	}
	return w.s.batchEnd, w.s.lossSlice
}

// drainBoundOf is drainBound for a given Stop deadline (zero: none).
func drainBoundOf(stopBy, now time.Time) (batchEnd time.Time, loss time.Duration) {
	end := stopBy
	if end.IsZero() {
		end = now.Add(drainBudget)
	}
	loss = min(lossRecordBudget, max(end.Sub(now), 0)/4)
	return end.Add(-loss), loss
}

// reportLoss makes the stop's loss visible after the process is gone, where
// audit_dropped_total is not: one ERROR line, and one Sync-committed record
// (core.audit.records_lost) in the log itself. When the store is the reason the
// batches failed it will often fail too, and the ERROR line is then the only
// trace, so a failed write is logged and nothing more.
//
// The record's context ends at the earliest of three things: end, the instant
// the whole drain must be over (the bound's end, the same instant as stopBy
// when the Stop context had a deadline); now+loss, so the record never takes
// longer than its slice even when the batches finished well before end (a Stop
// with no deadline, whose bound is drainBudget from the drain's start); and
// Shutdown giving up on the writer (lossCtx). The last is what keeps a write
// from outliving the Stop that is being waited for: after Shutdown returns
// unsettled the caller moves on to closing the storage, whose gate refuses a
// late commit, but a write still running into it is a wait or an error at
// shutdown that nothing accounted for. A writer that wakes after that finds
// lossCtx ended and starts no write. Nothing is held across build and write,
// so Shutdown never waits on a mutex for a whole fsync.
func (w *writer) reportLoss(end time.Time, loss time.Duration) {
	s := w.s
	parts := s.ctr.lossParts()
	total := parts.total()
	s.log.Error("audit: records dropped at shutdown", "dropped_at_stop", parts.AtStop, "dropped_queue_full", parts.QueueFull,
		"dropped_build_refused", parts.BuildRefused, "dropped_batch_failed", parts.BatchFailed, "dropped_total", total)
	switch {
	case s.lossCtx.Err() != nil:
		s.log.Error("audit: the stop was abandoned; the records-lost record is not written", "dropped_at_stop", s.ctr.byCause[dropAtStop].Load())
		return
	case loss <= 0 || !time.Now().Before(end):
		s.log.Error("audit: no time left for the records-lost record", "dropped_at_stop", s.ctr.byCause[dropAtStop].Load())
		return
	}
	// Not derived from abandonCtx, which the cut timer ends when the batches'
	// bound is reached, just before this slice begins.
	until := time.Now().Add(loss)
	if end.Before(until) {
		until = end
	}
	ctx, cancel := context.WithDeadline(s.lossCtx, until)
	defer cancel()
	rec, err := s.build(ctx, Event{
		Action: actionRecordsLost, Outcome: Error,
		Details: map[string]any{
			"dropped_at_stop": parts.AtStop, "dropped_queue_full": parts.QueueFull,
			"dropped_build_refused": parts.BuildRefused, "dropped_batch_failed": parts.BatchFailed,
			"dropped_total": total,
		},
	})
	if err == nil {
		err = s.sink.write(ctx, []Record{rec})
	}
	if err != nil {
		s.ctr.writeError(pathAsync)
		s.log.Error("audit: the records-lost record could not be written", "dropped_at_stop", parts.AtStop, "err", err)
		return
	}
	s.ctr.record(rec)
}
