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

	// stopExitWait is how long Shutdown keeps waiting for the writer to exit
	// after its context ended, so the report it returns is final and not a
	// race with the writer's last act. It covers a loss write that was already
	// in flight when the context ended (the writer starts none after that; see
	// reportLoss) and a little more: past it the writer is stuck in a sink that
	// ignores its context, and the report says it has not settled.
	stopExitWait = lossRecordBudget + 250*time.Millisecond

	// actionRecordsLost is the action of the record a shutdown that dropped
	// leaves behind (05-rbac §7.1).
	actionRecordsLost = "core.audit.records_lost"
)

// StopReport is what a stop cost the log. Dropped counts the records the
// stop lost: batches the drain could not write and what its bound left
// unwritten (a store that never started counts its queue). It does not count
// the queue-full drops of the running store; DroppedTotal does (the same
// number audit_dropped_total reports). Settled is false when the writer had
// not exited by the time Shutdown returned: Dropped is then a lower bound.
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
		s.ctr.drop(1)
		s.log.WarnContext(ctx, "audit: event refused and dropped", "action", e.Action, "err", err)
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state == stateStopped {
		s.ctr.drop(1)
		return
	}
	select {
	case s.q <- rec:
	default:
		s.ctr.drop(1)
	}
}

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
// on its own; Shutdown waits up to stopExitWait for that, then returns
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
			n := len(s.q)
			s.ctr.drop(n)
			s.stopDropped.Add(int64(n))
			for len(s.q) > 0 {
				<-s.q
			}
		}
		return s.report(true), nil
	}
	s.stopOnce.Do(func() {
		if d, ok := ctx.Deadline(); ok {
			s.stopBy = d
			// A write already in flight (the writer was inside one when the
			// stop came) runs under abandonCtx, not the drain's: ending that
			// context at the batches' bound is what lets the writer move on
			// to the drain's drop count and the loss record, inside d.
			end, _ := drainBoundOf(d, time.Now())
			s.cut = time.AfterFunc(max(time.Until(end), 0), s.abandonCancel)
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
		s.abandoned.Store(true)
		s.abandonCancel()
		wait := time.NewTimer(stopExitWait)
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
	return StopReport{Dropped: int(s.stopDropped.Load()), DroppedTotal: s.ctr.dropped.Load(), Settled: settled}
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
		s.ctr.drop(len(recs))
		if w.draining || s.stopRequested() {
			s.stopDropped.Add(int64(len(recs)))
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
// Stop leaves is counted as dropped, once, in stopDropped, and a drain that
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
			s.ctr.drop(len(recs))
			s.stopDropped.Add(int64(len(recs)))
			break
		}
		n := min(len(recs), s.opts.BatchMax)
		w.write(ctx, recs[:n])
		recs = recs[n:]
	}
	if dropped := s.stopDropped.Load(); dropped > 0 {
		w.reportLoss(dropped, batchEnd.Add(loss), loss)
	}
}

// drainBound is where the drain's batches must end and how long the loss
// record then gets. The bound is the Stop context's deadline when it had one,
// else now + drainBudget; the loss slice is the lesser of lossRecordBudget and
// a quarter of what the bound leaves, taken from its end, so the whole drain
// ends by the bound. A bound already passed leaves no slice.
func (w *writer) drainBound(now time.Time) (batchEnd time.Time, loss time.Duration) {
	return drainBoundOf(w.s.stopBy, now)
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
// (core.audit.records_lost) in the log itself. The record is written under
// loss, its own slice, and never longer; when the store is the reason the
// batches failed it will often fail too, and the ERROR line is then the only
// trace, so a failed write is logged and nothing more.
//
// end is the instant the whole drain must be over (the bound's end, the same
// instant as stopBy when the Stop context had a deadline): the record's context
// ends there, never a duration counted from whenever the drain got here, so a
// writer that was stuck in a sink and wakes late finds its slice already gone
// and starts no write. A Stop that gave up on the writer (abandoned) is never
// followed by a write either: the caller has moved on to closing the storage,
// and a record written into it then is a use-after-close.
func (w *writer) reportLoss(dropped int64, end time.Time, loss time.Duration) {
	s := w.s
	total := s.ctr.dropped.Load()
	s.log.Error("audit: records dropped at shutdown", "dropped_at_stop", dropped, "dropped_total", total)
	switch {
	case s.abandoned.Load():
		s.log.Error("audit: the stop was abandoned; the records-lost record is not written", "dropped_at_stop", dropped)
		return
	case loss <= 0 || !time.Now().Before(end):
		s.log.Error("audit: no time left for the records-lost record", "dropped_at_stop", dropped)
		return
	}
	// Not derived from abandonCtx, which a bound reached by the batches has
	// already ended: the record is the one write that is still tried, inside
	// the slice the bound kept for it.
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	rec, err := s.build(ctx, Event{
		Action: actionRecordsLost, Outcome: Error,
		Details: map[string]any{"dropped_at_stop": dropped, "dropped_total": total},
	})
	if err == nil {
		err = s.sink.write(ctx, []Record{rec})
	}
	if err != nil {
		s.ctr.writeError(pathAsync)
		s.log.Error("audit: the records-lost record could not be written", "dropped_at_stop", dropped, "err", err)
		return
	}
	s.ctr.record(rec)
}
