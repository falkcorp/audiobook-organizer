// file: core/internal/executor/dispatch.go
// guid: 159fa4ea-e5b1-45c1-abd9-61611bd6e318

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Dispatch deferral reasons: <ns>.ops.dispatch_deferred's reason values
// (5T.11).
const (
	deferKey       = "key"
	deferWriteSet  = "writeset"
	deferReady     = "ready"
	deferModuleCap = "module_cap"
	deferZombieCap = "zombie_cap"
	deferStandDown = "standdown"
	deferPaused    = "paused"
	deferGuarded   = "guaranteed" // a Guaranteed run (the backup) is running
	deferWindow    = "window"     // the run waits for its maintenance window (StartRequest.Window)
	deferHeld      = "held"
	// deferRefLock: an ID subject of the run is ref-locked by another run (an
	// item of a PerItem run, say); the claim never waits on a lock, so the run
	// is deferred and the next pass tries again.
	deferRefLock = "reflock"
)

// passLimit bounds the queued runs one dispatch pass reads.
const passLimit = 1000

// Run implements tasks.Executor.Run (5T.4 step 2): the pause marker, the
// stand-down markers, the resume sweep, then the dispatcher and watchdog.
// It returns once they are started; they run until Shutdown (ctx only
// bounds the boot writes).
func (e *executor) Run(ctx context.Context) error {
	e.mu.Lock()
	if e.runCalled {
		e.mu.Unlock()
		return ErrAlreadyRunning
	}
	e.runCalled = true
	e.mu.Unlock()
	p, paused, err := e.opts.Stores.Pause.Get(ctx)
	if err != nil {
		return err
	}
	if paused {
		e.setPaused(true)
		e.log.Info("task executor starts paused", "reason", p.Reason)
	}
	if err := e.consultStandDowns(ctx); err != nil {
		return err
	}
	if err := e.resumeSweep(ctx); err != nil {
		return err
	}
	if err := e.debounceReload(ctx); err != nil {
		return err
	}
	e.bg.Add(2)
	go e.dispatcher()
	go e.watchdog()
	if len(e.deb.kinds) > 0 {
		e.bg.Add(1)
		go e.debouncer()
	}
	e.wakeDispatcher()
	return nil
}

// dispatcher deliberately has no recover (F5-18 D-c review, B1: a nil logger
// on the release path took the process down, and the question was whether this
// loop should survive a panic in one run's start path). It should not, because
// a recovered panic leaves state that cannot be told apart from consistent:
//   - e.mu and a.pmu are taken and released by explicit Lock/Unlock pairs on
//     the claim path (claim, startAttempt's publish section, abandon: the
//     pairs around the e.running, e.holds and e.zombies updates), not defers. A
//     panic between a Lock and its Unlock leaves the mutex held; the recovered
//     dispatcher would go on, and every other path (Cancel, the run views, the
//     watchdog, Shutdown) would block on it for good, with the process still
//     up and no restart. A crash is the better failure.
//   - the claim has committed queued to running by the time startAttempt runs,
//     and a start is several in-memory steps: the e.running registration (the
//     key and write-set reservation the gates read), a.live and the published
//     attempt fields, the metrics callback, and e.bg.Add before the supervisor
//     and body goroutines exist (a panic between the Add and the go statements
//     leaves Shutdown waiting on a Done that never comes). A recover would have
//     to know which of those had happened to undo exactly those, and end the
//     committed row through the normal path as well.
//   - the stored rows are the source of truth: a restart loses the in-memory
//     state and the resume sweep decides every non-terminal row from storage
//     (the design of end_hold.go). That is the recovery path this executor
//     was built around, and it is consistent by construction.
//
// A panic in an attempt's own body is not this: attempt.body recovers it into a
// tasks.PanicError and the run fails through the ladder. The cost of leaving
// this loop bare is that a start path that panics every time crash-loops the
// process until it is fixed; it fails loudly where a recover would hide it.
func (e *executor) dispatcher() {
	defer e.bg.Done()
	t := time.NewTicker(e.config().DispatchTick)
	defer t.Stop()
	for {
		select {
		case <-e.bgCtx.Done():
			return
		case <-t.C:
		case <-e.wake:
		}
		e.dispatchOnce(e.bgCtx)
	}
}

// candidate is a queued run read by one pass.
type candidate struct {
	rec tasks.RunRecord
	d   *def
	key tasks.Key // the ConcurrencyKey the run would hold (def.keyFor its mode)
}

// dispatchOnce is one pass over the queue in dispatch order (priority, then
// enqueue time): every gate of 5T.3.4/5T.4, then the claim.
func (e *executor) dispatchOnce(ctx context.Context) {
	e.beginPass()
	e.retryHeldEnds(ctx)
	e.reapHolds(ctx)
	e.releaseWaitingDeps(ctx)
	var cands []candidate
	depth := map[[2]string]int64{}
	for rec, err := range e.runs.Queued(ctx) {
		if err != nil {
			e.ins.undecodable("run")
			continue
		}
		depth[[2]string{rec.Kind.Module(), prioName(rec.Priority)}]++
		c := candidate{rec: rec, d: e.defs[rec.Kind]}
		if c.d != nil {
			c.key = c.d.keyFor(rec.Mode)
		}
		cands = append(cands, c)
		if len(cands) >= passLimit {
			break
		}
	}
	e.ins.queueDepth(depth)
	now := e.now()
	prev := e.waitsNow()
	waits := map[tasks.RunID]wait{}
	// deferAs counts the deferral (once per run and reason, deferRun) and
	// records it for the run view and the wait gauge. Visibility only: it never
	// changes whether the run is deferred.
	deferAs := func(rec tasks.RunRecord, reason string, by blocker) {
		if e.deferRun(rec, reason) {
			waits[rec.ID] = newWait(rec, reason, by, now, prev)
		}
	}
	for _, c := range cands {
		if ctx.Err() != nil {
			return
		}
		if c.d == nil {
			if e.held(c.rec.Kind) {
				deferAs(c.rec, deferHeld, blocker{})
			}
			continue // unknown kind: the resume sweep's to drop at next boot
		}
		if e.held(c.rec.Kind) {
			deferAs(c.rec, deferHeld, blocker{})
			continue
		}
		ws, err := e.dispatchWrites(c.d, c.rec)
		if err != nil {
			e.subjectsFallback(c.rec, err)
			ws = c.d.writes
		}
		if reason, by, blocked := e.gate(c, ws); blocked {
			if reason == "notwhile" {
				e.toWaitingDeps(ctx, c.rec)
				continue
			}
			deferAs(c.rec, reason, by)
			continue
		}
		if e.cancelOrphan(ctx, c.rec) {
			continue // its parent was canceled (cascade.go): it ends canceled, never started
		}
		a := e.newAttempt(c, ws)
		hold, ok := e.refs.tryHoldSubjects(a, idRefs(ws))
		if !ok {
			deferAs(c.rec, deferRefLock, blocker{})
			continue
		}
		e.claim(ctx, a, hold)
	}
	e.publishWaits(waits)
}

// gate applies the dispatch gates to one queued run. A gate that holds the
// run returns its deferral reason and, for a key or write-set deferral, the
// running run behind it (any one of them when several qualify: the scan is in
// map order, as the reason's choice between key and writeset always was).
func (e *executor) gate(c candidate, ws []entity.Ref) (string, blocker, bool) {
	cfg := e.config()
	if c.rec.Window != "" && !c.rec.WindowReleased {
		return deferWindow, blocker{}, true
	}
	if !e.ready(c.d) {
		return deferReady, blocker{}, true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.paused && !e.whilePaused[c.d.kind] {
		return deferPaused, blocker{}, true
	}
	if e.guard != nil && !e.passesGuard(c.d, c.rec) {
		return deferGuarded, blocker{id: e.guard.id, kind: e.guard.rec.Kind}, true
	}
	if _, inProc := e.running[c.rec.ID]; inProc {
		return "", blocker{}, true // a zombie of this run's last attempt, or a claim in flight
	}
	if h := e.holds[c.key]; h != nil && h.liveLocked(e.now()) {
		return deferStandDown, blocker{}, true
	}
	for id, a := range e.passHeld {
		if _, still := e.running[id]; still {
			continue // checked below with the live counts
		}
		if a.key == c.key {
			return deferKey, blocker{id: a.id, kind: a.rec.Kind}, true
		}
		if writeConflict(a.writes, a.d.perItem, ws, c.d.perItem) {
			return deferWriteSet, blocker{id: a.id, kind: a.rec.Kind}, true
		}
	}
	live, nonSystem, perModule := 0, 0, 0
	for _, a := range e.running {
		if a.key == c.key {
			return deferKey, blocker{id: a.id, kind: a.rec.Kind}, true // zombies keep their key until their goroutine exits
		}
		if writeConflict(a.writes, a.d.perItem, ws, c.d.perItem) {
			return deferWriteSet, blocker{id: a.id, kind: a.rec.Kind}, true
		}
		if a.zombie {
			continue
		}
		live++
		if a.rec.Priority != tasks.PrioritySystem {
			nonSystem++
		}
		if a.d.module == c.d.module {
			perModule++
		}
	}
	if limit := cfg.ModuleMaxConcurrent[c.d.module]; limit > 0 && perModule >= limit {
		return deferModuleCap, blocker{}, true
	}
	if e.zombies[c.d.module] >= cfg.ZombieCap {
		return deferZombieCap, blocker{}, true
	}
	for _, a := range e.running {
		if !a.zombie && slices.Contains(c.d.c.NotWhile, a.d.kind) {
			return "notwhile", blocker{}, true
		}
	}
	if live >= cfg.Workers {
		return "", blocker{}, true
	}
	if c.rec.Priority != tasks.PrioritySystem && nonSystem >= cfg.Workers-cfg.SystemWorkers {
		return "", blocker{}, true
	}
	return "", blocker{}, false
}

// overlapsSet is the write-set conflict rule (5T.3.4): some ref of one set
// overlaps some ref of the other.
func overlapsSet(a, b []entity.Ref) bool {
	for _, x := range a {
		for _, y := range b {
			if tasks.Overlaps(x, y) {
				return true
			}
		}
	}
	return false
}

// writeConflict is the dispatch write-set rule between two runs
// (tasks.WriteSetsConflict, exported so apps can test their kinds against the
// same rule): aw and bw are their dispatch write sets, ap and bp their kinds'
// PerItem refs.
func writeConflict(aw, ap, bw, bp []entity.Ref) bool {
	return tasks.WriteSetsConflict(aw, ap, bw, bp)
}

// dispatchWrites is the write set a queued run claims at dispatch: none for a
// reads-only run (def.readsOnly: a Preview run of a PreviewReads definition,
// whose Subjects are not called), else writeSet. An error is the Subjects
// func's; the caller falls back to the declared writes.
func (e *executor) dispatchWrites(d *def, rec tasks.RunRecord) ([]entity.Ref, error) {
	if d.readsOnly(rec.Mode) {
		return nil, nil
	}
	return e.writeSet(d, rec.Params)
}

// idRefs is the ID refs of a dispatch write set: the subjects its run holds as
// ref locks from claim to exit.
func idRefs(ws []entity.Ref) []entity.Ref {
	var out []entity.Ref
	for _, r := range ws {
		if r.ID != "" {
			out = append(out, r)
		}
	}
	return out
}

// subjectsFallback logs, once per queued run, that its kind's Subjects
// func failed and the dispatcher is using the kind's whole write set. That
// fallback is safe but makes the run wait on everything, which reads exactly
// like a lock bug, so it is never silent.
func (e *executor) subjectsFallback(rec tasks.RunRecord, err error) {
	e.mu.Lock()
	seen := e.subjFail[rec.ID]
	e.subjFail[rec.ID] = true
	e.mu.Unlock()
	if seen {
		return
	}
	e.ins.subjectsFallback(rec.Kind)
	e.log.Warn("Subjects failed; the run waits on its kind's whole write set", "run", string(rec.ID), "kind", string(rec.Kind), "err", err)
}

// beginPass opens a dispatch pass: it advances the pass number and forgets the
// runs that went terminal during earlier passes (this pass reads the queue after
// this call, so it already sees them gone).
func (e *executor) beginPass() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pass++
	// The attempts running as the pass opens keep their key and write set for
	// the whole pass (gate). An attempt that exits mid-pass would otherwise
	// free its write set between two candidates: a run queued first and
	// deferred behind it would be passed over for one queued after it in the
	// same pass (issue 5524: each batch of a long scan enqueues its successor
	// as its last act, so the wake for that enqueue raced the batch's exit
	// and the successor took the write set every time, starving an earlier
	// merge for hours). The exit's own wake runs the next pass, where the
	// earlier run is gated first.
	e.passHeld = maps.Clone(e.running)
	for id, p := range e.left {
		if p < e.pass {
			delete(e.left, id)
			delete(e.subjFail, id)
		}
	}
}

// deferRun counts a deferral once per run and reason (a reason change
// counts again), so a run held for an hour is one sample, not 36,000. It
// reports whether the deferral was recorded: not for an empty reason, and not
// for a run that went terminal (canceled, say) since this pass read the queue.
// Such a run's dedupe entry was deleted by its terminal move, so recording the
// stale candidate would count a run that is gone a second time and leave an
// entry nothing ever deletes.
func (e *executor) deferRun(rec tasks.RunRecord, reason string) bool {
	if reason == "" {
		return false
	}
	e.mu.Lock()
	if p, gone := e.left[rec.ID]; gone && p >= e.pass {
		e.mu.Unlock()
		return false
	}
	same := e.deferred[rec.ID] == reason
	e.deferred[rec.ID] = reason
	e.mu.Unlock()
	if !same {
		e.ins.deferredRun(reason)
	}
	return true
}

// wait is the visibility record of one run the last dispatch pass deferred:
// the run view's Deferred, BlockedBy and DeferredSince, and the wait gauge's
// sample. It is built per pass beside the deferral counter's dedupe map
// (e.deferred), which it does not touch, so a blocker change is not counted
// again and a run that left the queue (claimed, canceled, past passLimit)
// simply is not in the next pass's record.
type wait struct {
	kind    tasks.Kind
	trigger tasks.Trigger
	reason  string
	blocker blocker   // running run behind a key or writeset deferral; zero otherwise
	since   time.Time // start of this run's unbroken deferral, whatever the reasons
}

// blocker is the running run behind a key or write-set deferral. Its kind rides
// with its ID because the ID may only be shown to a caller who may view that
// kind (view's BlockedBy rule, viewAs): the waiting run's own kind says nothing
// about whether its blocker's is visible.
type blocker struct {
	id   tasks.RunID
	kind tasks.Kind
}

// newWait is rec's wait record for a pass at now that deferred it for reason.
// since carries over from the previous pass's record of the same run, so a
// run held for hours shows its whole wait, and a reason or blocker change
// (a key holder replaced by a write-set holder, one blocker by another) does
// not restart it.
func newWait(rec tasks.RunRecord, reason string, by blocker, now time.Time, prev map[tasks.RunID]wait) wait {
	since := now
	if p, ok := prev[rec.ID]; ok {
		since = p.since
	}
	return wait{kind: rec.Kind, trigger: rec.Trigger, reason: reason, blocker: by, since: since}
}

// waitsNow is the last published pass record. The map is replaced whole by
// publishWaits and never changed after, so a reader may use it without e.mu.
func (e *executor) waitsNow() map[tasks.RunID]wait {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.waits
}

// publishWaits makes w the record the run view and the wait gauge read.
func (e *executor) publishWaits(w map[tasks.RunID]wait) {
	e.mu.Lock()
	e.waits = w
	e.mu.Unlock()
}

// ready reports whether every Ready signal of d is Up or Degraded now
// (health.Registry.Wait on a done context answers without blocking). A
// pending set gets one waiter goroutine that wakes the dispatcher when it
// is satisfied; waiting runs hold no worker, key or clock (5T.4 step 2).
func (e *executor) ready(d *def) bool {
	reg := e.opts.Health
	if reg == nil {
		return true
	}
	ids := d.c.Ready
	if ids == nil {
		ids = []tasks.ReadySignal{tasks.SignalStorage}
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if reg.Wait(done, ids...) == nil {
		return true
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	slices.Sort(parts)
	key := strings.Join(parts, "\x00")
	e.mu.Lock()
	if e.waiting[key] || e.shutting {
		e.mu.Unlock()
		return false
	}
	e.waiting[key] = true
	e.bg.Add(1)
	e.mu.Unlock()
	go func(ids []health.ComponentID) {
		defer e.bg.Done()
		err := reg.Wait(e.bgCtx, ids...)
		e.mu.Lock()
		delete(e.waiting, key)
		e.mu.Unlock()
		if err == nil {
			e.wakeDispatcher()
		}
	}(slices.Clone(ids))
	return false
}

// newAttempt is the attempt a claim of c would start, with its dispatch write
// set ws.
func (e *executor) newAttempt(c candidate, ws []entity.Ref) *attempt {
	return &attempt{e: e, d: c.d, id: c.rec.ID, writes: ws, key: c.key, done: make(chan struct{}), wmu: newRunLock()}
}

// claim reserves the run in process (so the gates see its key and write
// set at once), then commits queued→running with attempt+1 and fence+1
// (5T.4 step 3) and starts the attempt. Losing the CAS drops the
// reservation. hold releases the run's subject locks (tryHoldSubjects): it
// becomes one of the attempt's locks, released with the others when the
// attempt exits or the claim is given back.
func (e *executor) claim(ctx context.Context, a *attempt, hold func()) {
	a.lmu.Lock()
	a.lnext++
	a.locks = map[uint64]func(){a.lnext: hold}
	a.lmu.Unlock()
	e.mu.Lock()
	if e.shutting {
		e.mu.Unlock()
		a.releaseLocks()
		return
	}
	e.running[a.id] = a
	delete(e.deferred, a.id)
	delete(e.subjFail, a.id)
	e.mu.Unlock()
	now := e.now()
	rec, err := e.move(ctx, a.id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State != tasks.StateQueued {
			return cur, tasks.RunEvent{}, errStale(cur, "claim")
		}
		next := cur
		next.State, next.Reason = tasks.StateRunning, ""
		next.Attempt, next.FenceEpoch = cur.Attempt+1, cur.FenceEpoch+1
		next.ClaimDone = cur.Done // the restart guard's progress baseline (resume.go)
		if next.Started.IsZero() {
			next.Started = now
		}
		return next, tasks.RunEvent{Event: "claim", At: now}, nil
	}, nil)
	if err != nil {
		a.releaseLocks()
		e.mu.Lock()
		delete(e.running, a.id)
		e.mu.Unlock()
		if !errors.Is(err, tasks.ErrRunConflict) && ctx.Err() == nil {
			e.log.Warn("claim failed", "run", a.id, "err", err)
		}
		return
	}
	e.startAttempt(a, rec) // releases the claim instead when Shutdown overtook it
}

// release returns a claimed run that never started to the queue. A claim
// whose record already shows a committed cancel or watchdog stop ends by
// that stop instead (canceled, never started), whether or not stop had yet
// handed the attempt its cause (it commits its move first, then sets
// stopCause under e.mu). Re-queuing such a run would undo the cancel, and a
// CAS that wanted running would fail and leave the run stopping with no
// attempt until the next boot, with a repeat Cancel answering nil.
func (e *executor) release(a *attempt, rec tasks.RunRecord) {
	edit := func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.Attempt != rec.Attempt || cur.FenceEpoch != rec.FenceEpoch {
			return cur, tasks.RunEvent{}, errStale(cur, "release")
		}
		next := cur
		switch {
		case cur.State == tasks.StateRunning:
			next.State = tasks.StateQueued
			next.Attempt = cur.Attempt - 1
			return next, tasks.RunEvent{Event: "release"}, nil
		case cur.State == tasks.StateStopping && (cur.Reason == reasonCancel || cur.Reason == reasonWatchdog):
			// The watchdog half is defensive and unreachable today: watchOnce
			// stops only live attempts (watchdog.go, the a.live filter under
			// e.mu), and release only ever sees an attempt that never went live.
			next.State, next.Finished = tasks.StateCanceled, e.now()
			return next, tasks.RunEvent{Event: "cancel", Reason: cur.Reason}, nil
		}
		return cur, tasks.RunEvent{}, errStale(cur, "release")
	}
	edit, decided := tracked(edit)
	if _, err := e.move(context.Background(), a.id, edit, nil); err != nil && !errors.Is(err, tasks.ErrRunConflict) {
		// The claimed run's row still reads running. Hold the release, so an
		// await and Cancel do not take it for live, and retry it. The intent is
		// what the edit decided from its last read: queued, or canceled when a
		// cancel committed first.
		e.holdEnd(a.id, endIntent{edit: edit, decided: decided, state: tasks.StateQueued, class: storage.FaultKind(err),
			text: "the run's release was not stored (" + storage.FaultKind(err) + ")"})
	}
	a.releaseLocks()
	e.mu.Lock()
	delete(e.running, a.id)
	e.mu.Unlock()
}

// startAttempt builds the attempt's context, clock and resume state and
// starts its goroutine and supervisor. A claim that Shutdown or a
// stand-down of its key overtook is released to the queue instead
// (claimed-not-started, 5T.4 step 4; the dispatch gate then defers it while
// the hold lives). Both checks and a.live are one decision under e.mu, the
// lock Shutdown takes its view of the live attempts under and standDown
// sets its hold and picks its victims under: an attempt is either in that
// view (so it is canceled, or quiesced, like any live run) or never goes
// live. A check made before this critical section would let an attempt go
// live just after the view and run on past Shutdown, or beside a hold on
// its key, with its fence intact. A claim overtaken after a cancel committed
// is not re-queued: release ends it by that stop, so the cancel stands
// whether or not the attempt had been handed its cause yet.
func (e *executor) startAttempt(a *attempt, rec tasks.RunRecord) {
	// The attempt's logger first: the release below, and every hold it can
	// make, is reached before the critical section that used to set it.
	a.log = e.log.With("run_id", string(a.id), "kind", string(a.d.kind), "attempt", rec.Attempt)
	start := e.now()
	deadline := start.Add(a.d.timeout)
	zeroFrom := e.zeroFrom(a.id, rec.Attempt)
	base, cancel := context.WithCancelCause(context.WithoutCancel(e.bgCtx))
	ctx, stop := newRunDeadline(context.WithValue(base, runKey{}, runInfo{id: a.id, module: a.d.module, kind: a.d.kind, origin: rec.Origin, windowChecked: rec.WindowChecked, childrenChecked: rec.ChildrenChecked, grants: rec.Grants}), deadline)
	a.lastReport.Store(start.UnixNano())
	// Publish every field the gates, cancel, the watchdog and the metrics
	// callback read in one critical section: they read them under e.mu
	// (or after taking the attempt from e.running under it).
	e.mu.Lock()
	if h := e.holds[a.key]; e.shutting || h != nil && h.liveLocked(start) {
		e.mu.Unlock()
		cancel(nil)
		stop()
		e.release(a, rec)
		e.wakeDispatcher() // the gate decides again: deferred while the hold lives
		return
	}
	a.rec, a.n, a.fence = rec, rec.Attempt, rec.FenceEpoch
	a.start, a.deadline, a.zeroFrom = start, ctx, zeroFrom
	a.resumed = rec.Attempt > 1 && rec.Attempt != zeroFrom
	a.ctx = ctx
	a.cancel = func(cause error) { cancel(cause); stop() }
	a.live = true
	guarded := e.guardStartedLocked(a)
	e.gateChangedLocked() // it may slow others (slowedByLocked)
	a.pmu.Lock()
	// The run's stored progress is where a resumed attempt starts, so one
	// that reports nothing does not zero it at its end (ResumeFromZero's
	// requeue has already zeroed it).
	a.pDone, a.pTotal, a.pCurrent = rec.Done, rec.Total, rec.Current
	if isPauseLine(rec.Current) { // a crash while parked left it: this attempt says anew if it waits
		a.pCurrent, a.pDirty = "", true
		a.armFlushLocked(start)
	}
	a.pmu.Unlock()
	pending := a.stopCause // a stop that committed while the attempt was claimed but not live
	e.mu.Unlock()
	if pending != nil {
		a.cancel(pending)
	}
	e.ins.runStarted(a)
	e.bg.Add(1)
	if guarded {
		e.bg.Add(1)
		go e.watchGuard(a)
	}
	go a.supervise()
	go a.run(pending == nil)
}

// zeroFrom is the attempt from which ResumeFromZero voids earlier
// checkpoints (0: none voided). A marker that cannot be read or decoded
// voids every checkpoint before this attempt, so a broken marker can only
// redo work, never resume from voided state.
func (e *executor) zeroFrom(id tasks.RunID, attempt int) int {
	raw, ok, err := e.runs.Checkpoint(context.Background(), id, ckptZero)
	if err == nil && !ok {
		return 0
	}
	var n int
	if err == nil {
		err = json.Unmarshal(unwrapData(raw), &n)
	}
	if err != nil {
		e.log.Warn("from-zero marker unreadable; earlier checkpoints are void for this attempt", "run", string(id), "err", err)
		return attempt
	}
	return n
}

// unwrapData is a checkpoint's data, wrapped or not.
func unwrapData(raw []byte) []byte {
	d, _, _ := unwrapCkpt(raw)
	return d
}

// attemptExited runs when an attempt goroutine returns: the run leaves the
// in-process set (a zombie frees its key, write set and zombie-cap slot
// now), its ref locks and stand-down holds are released.
func (e *executor) attemptExited(a *attempt) {
	a.releaseLocks()
	e.releaseHolds(a)
	e.mu.Lock()
	a.exited = true
	e.guardEndedLocked(a)
	e.gateChangedLocked()
	if e.running[a.id] == a {
		delete(e.running, a.id)
	}
	if a.zombie {
		e.zombies[a.d.module]--
		if e.zombies[a.d.module] <= 0 {
			delete(e.zombies, a.d.module)
		}
	}
	e.mu.Unlock()
	close(a.done)
	a.cancel(context.Canceled)
	e.wakeDispatcher()
}

// abandon revokes an attempt's fence and ends its row when its body did not
// honour a stop within the grace (5T.3.6): the in-process fence first, under
// the per-run writer, so no ledger write is in flight; then the CAS with
// FenceEpoch+1, so a stale write of this attempt fails the store's check
// too; the goroutine is a zombie until it exits.
func (e *executor) abandon(a *attempt, state tasks.RunState, reason string) {
	a.wmu.Lock()
	already := a.fenced.Swap(true)
	a.wmu.Unlock()
	if already {
		return
	}
	e.mu.Lock()
	if a.exited {
		e.mu.Unlock()
		return
	}
	a.zombie = true
	e.guardEndedLocked(a)
	e.gateChangedLocked()
	e.zombies[a.d.module]++
	e.mu.Unlock()
	edit := func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State.Terminal() || cur.Attempt != a.n || cur.FenceEpoch != a.fence {
			return cur, tasks.RunEvent{}, errStale(cur, "abandon")
		}
		next := cur
		state, reason := state, reason
		if cur.State == tasks.StateStopping && cur.Reason == reasonCancel && !state.Terminal() {
			// A cancel that replaced a quiesce or shutdown under way is final,
			// as at the attempt's own end (endEdit): the abandon must not
			// re-queue or interrupt a run the caller canceled, however late
			// the move is committed.
			state, reason = tasks.StateCanceled, reasonCancel
		}
		next.State, next.Reason = state, reason
		next.FenceEpoch = cur.FenceEpoch + 1
		if state.Terminal() {
			next.Finished = e.now()
		}
		return next, tasks.RunEvent{Event: "abandon", Reason: reason}, nil
	}
	edit, decided := tracked(edit)
	if _, err := e.move(context.Background(), a.id, edit, nil); err != nil && !errors.Is(err, tasks.ErrRunConflict) {
		e.holdEnd(a.id, endIntent{edit: edit, decided: decided, state: state, class: storage.FaultKind(err),
			text: "the run's abandon was not stored (" + storage.FaultKind(err) + ")"})
	}
	a.log.Warn("attempt abandoned after its grace; its goroutine is a zombie until it returns", "state", state, "grace", a.d.grace)
	e.wakeDispatcher()
}

// toWaitingDeps moves a queued run whose NotWhile kinds are running to
// waiting_deps; releaseWaitingDeps moves it back when they are not.
func (e *executor) toWaitingDeps(ctx context.Context, rec tasks.RunRecord) {
	_, err := e.move(ctx, rec.ID, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State != tasks.StateQueued {
			return cur, tasks.RunEvent{}, errStale(cur, "wait")
		}
		next := cur
		next.State, next.Reason = tasks.StateWaitingDeps, reasonNotWhile
		return next, tasks.RunEvent{Event: "wait", Reason: reasonNotWhile}, nil
	}, nil)
	if err != nil && !errors.Is(err, tasks.ErrRunConflict) {
		e.log.Warn("run not moved to waiting_deps; the next dispatch pass retries", "run", string(rec.ID), "err", err)
	}
}

func (e *executor) releaseWaitingDeps(ctx context.Context) {
	q := tasks.RunQuery{States: []tasks.RunState{tasks.StateWaitingDeps}, Limit: passLimit}
	var ids []tasks.RunID
	for rec, err := range e.runs.List(ctx, q) {
		if err != nil {
			e.ins.undecodable("run")
			continue
		}
		d := e.defs[rec.Kind]
		if d == nil || e.held(rec.Kind) {
			continue
		}
		e.mu.Lock()
		blocked := false
		for _, a := range e.running {
			if !a.zombie && slices.Contains(d.c.NotWhile, a.d.kind) {
				blocked = true
			}
		}
		e.mu.Unlock()
		if !blocked {
			ids = append(ids, rec.ID)
		}
	}
	for _, id := range ids {
		_, err := e.move(ctx, id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
			if cur.State != tasks.StateWaitingDeps {
				return cur, tasks.RunEvent{}, errStale(cur, "unwait")
			}
			next := cur
			next.State, next.Reason = tasks.StateQueued, ""
			return next, tasks.RunEvent{Event: "unwait"}, nil
		}, nil)
		if err != nil && !errors.Is(err, tasks.ErrRunConflict) {
			e.log.Warn("waiting run not released; the next dispatch pass retries", "run", string(id), "err", err)
		}
	}
}

// keyHeld reports whether a live stand-down hold covers key.
func (e *executor) keyHeld(key tasks.Key) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.holds[key]
	return h != nil && h.liveLocked(e.now())
}

// setPaused flips the in-process pause gate.
func (e *executor) setPaused(p bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p == e.paused {
		return
	}
	e.paused = p
	e.gateChangedLocked()
}

// awaitRelaysPerLimit is how many times per ProgressTimeout await stamps
// the awaiting run's liveness while the child is alive: three, so one late
// or missed relay (a slow store read, a scheduling hiccup) still leaves the
// run well inside its watchdog limit. The relay period is floored at
// DispatchTick, so a kind whose ProgressTimeout is under three dispatch
// ticks gets fewer relays per limit, and one under a single tick none to
// spare; no real kind sets a limit that small (the derived one is at least a
// minute).
const awaitRelaysPerLimit = 3

// awaitSelfBlock names why a queued or waiting child, started by the run of
// attempt a, can never be dispatched while a runs, or returns "". These are
// the dispatch gates that count the running parent itself: the same
// ConcurrencyKey (deferKey), an overlapping write set (deferWriteSet) and a
// NotWhile naming the parent's kind (the child waits in waiting_deps and is
// never released). A parent that awaits such a child would be held until its
// own Timeout, and the relay would keep the watchdog from breaking the
// deadlock. Gates that depend on global load (every worker taken) are
// ordinary queueing and are not checked.
func (e *executor) awaitSelfBlock(a *attempt, child tasks.RunRecord) string {
	cd := e.defs[child.Kind]
	if cd == nil {
		return ""
	}
	if ck := cd.keyFor(child.Mode); ck == a.key {
		return fmt.Sprintf("it shares the ConcurrencyKey %q", ck)
	}
	ws, err := e.dispatchWrites(cd, child)
	if err != nil {
		ws = cd.writes // the dispatcher's own fallback
	}
	// The strict rule, not writeConflict: a PerItem child would dispatch
	// beside this run, but any item of it that needs one of this run's
	// subjects waits on this run's subject hold while this run waits on the
	// child, which is a deadlock until the Timeout. Refusing is the safe
	// answer here.
	if overlapsSet(a.writes, ws) {
		return "its write set overlaps this run's"
	}
	if slices.Contains(cd.c.NotWhile, a.d.kind) {
		return fmt.Sprintf("its NotWhile names %s", a.d.kind)
	}
	return ""
}

// awaitAlive reports whether a child in state s will advance without a
// person or a restart: queued, waiting for its dependencies, running,
// stopping (its grace is bounded), or quiesced (a stand-down hold is
// released by its holder's exit or its lease's expiry, and the run is then
// re-queued). An interrupted child waits for the next boot and one awaiting
// a decision for a person; neither is alive, so neither keeps the waiting
// run alive either.
func awaitAlive(s tasks.RunState) bool {
	switch s {
	case tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping, tasks.StateInterruptedQuiesced:
		return true
	default:
		return false
	}
}

// await is rc.Await (HEAD's childop, re-implemented): it returns the run's
// outcome once it is terminal; the attempt's context ends the wait (a
// cancel, a stop, or the attempt's Timeout deadline, with that cause).
//
// While the child is alive (awaitAlive) it also stamps the awaiting
// attempt's liveness, the watchdog's input, awaitRelaysPerLimit times per
// the awaiting kind's ProgressTimeout, so a parent blocked on a long child
// is not stopped as silent. The stamp is in memory (no store write); the
// cost is one run read per relay. It is liveness only: it neither counts as
// progress for ErrContinueInPlace nor marks the run as having reported.
// There is no goroutine: the stamps are written by the waiting goroutine
// itself, so they stop the moment the wait returns, the child is found
// terminal, or the context ends.
//
// Before it waits, it refuses a queued child that can never start while this
// run runs (awaitSelfBlock) with ErrAwaitSelfBlocked, at once, rather than
// wait for the run's Timeout.
//
// A child that is stalled is the child's own watchdog's business: when it
// stops the child, the run goes terminal and this returns. A child that no
// watchdog covers (queued, Batch, Fixer, Uninterruptible) is waited on
// until the awaiting attempt's own Timeout.
func (e *executor) await(a *attempt, id tasks.RunID) (tasks.Outcome, error) {
	ctx := a.ctx
	relay := time.NewTicker(max(a.d.progTO/awaitRelaysPerLimit, e.config().DispatchTick))
	defer relay.Stop()
	checked := false // the self-block gates cannot change while this run runs
	for {
		sig := e.termSignal()
		rec, err := e.runs.Get(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return tasks.Outcome{}, context.Cause(ctx) // the read lost a race with the stop: report the stop's cause, not the bare ctx error
			}
			return tasks.Outcome{}, err
		}
		if rec.State.Terminal() {
			return tasks.Outcome{State: rec.State, Result: rec.Result, Err: rec.Error}, nil
		}
		if !checked && (rec.State == tasks.StateQueued || rec.State == tasks.StateWaitingDeps) {
			checked = true
			if why := e.awaitSelfBlock(a, rec); why != "" {
				return tasks.Outcome{}, fmt.Errorf("%w: %s %s: %s", ErrAwaitSelfBlocked, rec.Kind, rec.ID, why)
			}
		}
		// A run whose end is held in memory (end_hold.go) reads running but is not
		// advancing: no relay, so this run's own watchdog judges it.
		if awaitAlive(rec.State) && e.endHeld(rec) == "" {
			a.relayLiveness()
		}
		select {
		case <-sig:
		case <-relay.C:
		case <-ctx.Done():
			return tasks.Outcome{}, context.Cause(ctx)
		}
	}
}

// pauseExempt builds the RunWhilePaused set (F7-09 ruling R24), refusing an
// entry that names no registered definition: an exemption for a kind the
// executor cannot run is a wiring mistake, not a no-op.
func pauseExempt(kinds []tasks.Kind, defs map[tasks.Kind]*def) (map[tasks.Kind]bool, error) {
	out := make(map[tasks.Kind]bool, len(kinds))
	for _, k := range kinds {
		if _, ok := defs[k]; !ok {
			return nil, fmt.Errorf("executor: RunWhilePaused names %s, which is not a registered kind", k)
		}
		out[k] = true
	}
	return out, nil
}
