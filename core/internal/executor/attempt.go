// file: core/internal/executor/attempt.go
// guid: 4ad76723-6fc7-4bac-840b-f169142b4af9

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Reserved checkpoint names: the executor's own records. storedName refuses
// a run body any name with the "core." prefix.
const (
	ckptZero     = "core.zero"     // the attempt from which earlier checkpoints are void (ResumeFromZero)
	ckptApproved = "core.approved" // a Fixer apply run's approved rows
	ckptRC       = "core.rc"       // RC.Checkpoint's value (the SDK passes the name "", which the store refuses)
	chunkAttempt = "core.attempt"  // Chunk.Counters entry: the attempt that wrote the chunk
)

// Stop reasons: the RunView.Reason tokens the executor writes.
const (
	reasonCancel   = "cancel"
	reasonShutdown = "shutdown"
	reasonQuiesce  = "quiesce"
	reasonTimeout  = "timeout"
	reasonError    = "error"
	reasonWatchdog = tasks.ReasonWatchdog

	// reasonEndNotStored ends a run whose success could not be stored with its
	// Result: failed, with the refusal in its Error (end_ladder.go).
	reasonEndNotStored = "end_not_stored"
)

// attempt is one claimed attempt of a run: the RunHost behind its RC and
// ItemRCs and the per-run writer (5T.7) its ledger writes go through.
type attempt struct {
	e      *executor
	d      *def
	id     tasks.RunID
	rec    tasks.RunRecord // as claimed
	n      int
	fence  uint64
	writes []entity.Ref
	// key is the ConcurrencyKey the run holds (def.keyFor its mode): the
	// gates, stand-downs and the quiesce check read it, never d.key.
	key tasks.Key
	log *slog.Logger

	zeroFrom int // checkpoints and chunks of earlier attempts are void
	resumed  bool
	start    time.Time
	deadline time.Time

	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}

	fenced atomic.Bool
	// holdLost is set, under e.mu, when a stand-down hold of this attempt lapsed
	// (Renew or the reaper found it expired); the run's writer refuses from then on
	// and its context is canceled with tasks.ErrHoldLost (writable).
	holdLost   atomic.Bool
	wmu        runLock // the per-run writer: every ledger write of this run
	lastReport atomic.Int64
	lastRenew  atomic.Int64 // UnixNano of the last progress-driven hold renewal (renewOnProgress)
	reported   atomic.Bool
	progressed atomic.Bool
	ckptd      atomic.Bool
	struckCkpt atomic.Bool
	seq        atomic.Uint64 // intent and log page numbering within this attempt

	pmu      sync.Mutex
	pDone    int
	pTotal   int
	pCurrent string
	pDirty   bool
	pLast    time.Time
	pTimer   *time.Timer // the trailing flush, nil when none is pending
	pClosed  bool        // the attempt has ended: no flush is armed or run
	pending  map[string][]byte
	ckptLast time.Time

	lmu   sync.Mutex
	locks map[uint64]func()
	lnext uint64

	// Guarded by e.mu.
	stopping string // "", cancel, shutdown, quiesce, watchdog
	// stopCause is the cause of a stop recorded on the attempt, applied by
	// startAttempt when the stop committed before the attempt went live.
	stopCause error
	zombie    bool
	exited    bool
	live      bool // startAttempt published the fields above

	holds []*standHold
}

// ckptEnvelope wraps every checkpoint this executor writes with the attempt
// that wrote it, so ResumeFromZero can void earlier ones without deleting.
type ckptEnvelope struct {
	A int             `json:"core_attempt"`
	V json.RawMessage `json:"v"`
}

// --- tasks.RunHost ---

func (a *attempt) Context() context.Context { return a.ctx }
func (a *attempt) RunID() tasks.RunID       { return a.id }
func (a *attempt) Kind() tasks.Kind         { return a.d.kind }
func (a *attempt) Mode() tasks.Mode         { return a.rec.Mode }
func (a *attempt) Trigger() tasks.Trigger   { return a.rec.Trigger }
func (a *attempt) Actor() tasks.Actor       { return a.rec.Actor }
func (a *attempt) Log() *slog.Logger        { return a.log }
func (a *attempt) Writer() tasks.Writer     { return &writer{a: a} }
func (a *attempt) Resumed() bool            { return a.resumed }
func (a *attempt) Deadline() time.Time      { return a.deadline }

// ShouldYield: Deadline − now < max(10% of Timeout, 1 min) (5T.3.6).
func (a *attempt) ShouldYield() bool {
	return a.deadline.Sub(a.e.now()) < max(a.d.timeout/10, time.Minute)
}

func (a *attempt) Phase(name string) (end func()) {
	a.log.Debug("phase", "phase", name)
	return func() {}
}

// PutRow uses the per-run writer so a superseded attempt cannot upsert.
func (a *attempt) PutRow(row tasks.Row) error {
	store, ok := a.e.runs.(tasks.RowPutter)
	if !ok {
		return errors.New("executor: run store does not support PutRow")
	}
	return a.ledger(a.ctx, func(ctx context.Context, b *storage.Batch) error {
		return store.PutRow(ctx, b, a.id, row)
	})
}

// Checkpoint stages v under name, throttled by min_checkpoint_interval: the
// newest value of each name waits in memory until the interval has passed
// and is flushed with the next write or when the attempt ends. A write
// error fails a ResumeContinue run (resume would be unsound) and is a WARN
// otherwise (5T.5).
func (a *attempt) Checkpoint(name string, v any) error {
	name, err := storedName(name)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("executor: checkpoint %q: %w", name, err)
	}
	env, err := json.Marshal(ckptEnvelope{A: a.n, V: raw})
	if err != nil {
		return err
	}
	a.pmu.Lock()
	due := a.e.now().Sub(a.ckptLast) >= a.e.config().MinCheckpointInterval
	if name != ckptRC && !due {
		// No flush will check the fence on this call. Reject a superseded
		// writer before accepting a pending value. The eventual flush still
		// checks the ledger again in its own batch.
		a.pmu.Unlock()
		cur, err := a.e.runs.Get(context.WithoutCancel(a.ctx), a.id)
		if err != nil {
			return a.ckptResult(err)
		}
		if !a.ownsLedger(cur) {
			return tasks.ErrFenced
		}
		a.pmu.Lock()
	}
	if name != ckptRC && (a.pClosed || a.fenced.Load()) {
		a.pmu.Unlock()
		return tasks.ErrFenced
	}
	if a.pending == nil {
		a.pending = map[string][]byte{}
	}
	a.pending[name] = env
	a.pmu.Unlock()
	a.ckptd.Store(true)
	if !due {
		return nil
	}
	err = a.flushLedger(a.ctx)
	if name != ckptRC && errors.Is(err, tasks.ErrFenced) {
		return err
	}
	return a.ckptResult(err)
}

// storedName maps a run body's checkpoint name to the stored one: "" (the
// name RC.Checkpoint and RC.Restore pass) is ckptRC, and a name in the
// executor's reserved "core." space is refused, so a body can neither
// forge nor read the executor's own records (an approval, the zero mark).
func storedName(name string) (string, error) {
	if name == "" {
		return ckptRC, nil
	}
	if err := tasks.ValidateCheckpointName(name); err != nil {
		return "", err
	}
	return name, nil
}

func (a *attempt) ckptResult(err error) error {
	if err == nil {
		return nil
	}
	if a.d.c.Resume == tasks.ResumeContinue {
		return fmt.Errorf("executor: checkpoint write: %w", err)
	}
	a.log.Warn("checkpoint write failed; the run continues (its resume policy is not continue)", "err", err)
	return nil
}

// Restore reads name: this attempt's newest pending value first, then the
// stored one unless a ResumeFromZero voided it.
func (a *attempt) Restore(name string, v any) (bool, error) {
	name, err := storedName(name)
	if err != nil {
		return false, err
	}
	a.pmu.Lock()
	env, ok := a.pending[name]
	a.pmu.Unlock()
	if !ok {
		raw, found, err := a.e.runs.Checkpoint(a.ctx, a.id, name)
		if err != nil {
			return false, err
		}
		if !found || len(raw) == 0 {
			return false, nil
		}
		env = raw
	}
	data, attemptOf, wrapped := unwrapCkpt(env)
	if wrapped && attemptOf < a.zeroFrom || !wrapped && a.zeroFrom > 0 {
		return false, nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("executor: restore %q: %w", name, err)
	}
	return true, nil
}

// unwrapCkpt returns a checkpoint's data and writing attempt; a value this
// executor did not wrap (a run the cutover imported, 5T.3.6) is returned as
// is with wrapped false.
func unwrapCkpt(raw []byte) (data []byte, attemptOf int, wrapped bool) {
	var env ckptEnvelope
	if json.Unmarshal(raw, &env) == nil && env.A > 0 && env.V != nil {
		return env.V, env.A, true
	}
	return raw, 0, false
}

// ReportProgress records progress; the per-run writer persists it at most
// once per ProgressInterval (the newest numbers win), by a trailing flush for
// an update that lands inside the window, and at attempt end.
func (a *attempt) ReportProgress(done int64, total tasks.Total) {
	a.progress(done, total, "", false)
}

// ReportUpdate sets done, total and the status line together and appends the
// line to the log as Note does. The three reach the stream in one progress
// write, so a status line is never published against the previous position
// (a Set followed by a Note is not: the Set's due tick restarts the window and
// the Note then waits for the trailing flush).
func (a *attempt) ReportUpdate(done int64, total tasks.Total, msg string) {
	if msg == "" {
		a.progress(done, total, "", false)
		return
	}
	due := a.setProgress(done, total, msg, true)
	a.appendNote(msg)
	if due {
		a.tick(a.ctx)
	}
}

func (a *attempt) ItemsProgress(done, total int64, current string) {
	n := tasks.Unknown()
	if total > 0 {
		n = tasks.Known(total)
	}
	a.progress(done, n, current, true)
}

func (a *attempt) progress(done int64, total tasks.Total, current string, setCurrent bool) {
	if a.setProgress(done, total, current, setCurrent) {
		a.tick(a.ctx)
	}
}

// setProgress stores the newest numbers (and label, when setCurrent) and
// reports whether a tick is due now. An update that is not due arms the
// trailing flush, so it is published within one ProgressInterval of the last
// write rather than waiting for a later call or the end of the attempt.
func (a *attempt) setProgress(done int64, total tasks.Total, current string, setCurrent bool) (due bool) {
	a.Touch()
	if int(done) > a.rec.Done {
		a.progressed.Store(true) // past this attempt's starting point: ErrContinueInPlace's first proof
	}
	n, known := total.Value()
	if !known {
		n = 0
	}
	now := a.e.now()
	a.pmu.Lock()
	defer a.pmu.Unlock()
	a.pDone, a.pTotal, a.pDirty = int(done), int(n), true
	if setCurrent {
		a.pCurrent = current
	}
	if a.tickDueLocked(now) {
		return true
	}
	a.armFlushLocked(now)
	return false
}

// tickDueLocked reports whether a progress tick is due at now, and if so
// restarts the throttle window. Progress, Note and the trailing flush share
// the window, so together they write at most one tick per ProgressInterval.
// A checkpoint flush (flushLedger) also writes the progress row with the
// ledger, outside this window, as it did before the throttle shared it.
// a.pmu must be held.
func (a *attempt) tickDueLocked(now time.Time) bool {
	if now.Sub(a.pLast) < a.e.config().ProgressInterval {
		return false
	}
	a.pLast = now
	return true
}

// armFlushLocked starts the trailing-edge timer at the end of the current
// window unless one is pending, the attempt has ended or it is fenced. The
// timer is one-shot (time.AfterFunc: no goroutine exists until it fires) and
// stopFlush cancels it at the attempt's end. a.pmu must be held.
func (a *attempt) armFlushLocked(now time.Time) {
	if a.pTimer != nil || a.pClosed || a.fenced.Load() {
		return
	}
	a.pTimer = time.AfterFunc(max(a.pLast.Add(a.e.config().ProgressInterval).Sub(now), 0), a.flushTrailing)
}

// flushTrailing publishes what an in-window update left dirty. It takes the
// per-run writer first and checks pClosed under it, so a flush that races the
// attempt's end either completes before finish's own tick or sees the attempt
// closed and writes nothing: no progress write follows the final move.
func (a *attempt) flushTrailing() {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	a.pmu.Lock()
	a.pTimer = nil
	if a.pClosed || !a.pDirty {
		a.pmu.Unlock()
		return
	}
	// The timer may have waited on wmu while a due update took this window's
	// write and restarted it: writing now would be a second write in the
	// window. Re-arm for the rest of it instead; the dirty state goes out then.
	now := a.e.now()
	if now.Sub(a.pLast) < a.e.config().ProgressInterval {
		a.armFlushLocked(now)
		a.pmu.Unlock()
		return
	}
	a.pLast = now // the flush is this window's write
	a.pmu.Unlock()
	a.tickLocked(a.e.bgCtx)
}

// stopFlush closes the attempt to further flushes and cancels a pending one.
// finish calls it before anything else (a yield or a stop is a finish; a
// fenced attempt's finish returns right after it), and run defers it as well:
// a body that calls runtime.Goexit never reaches finish, and the deferred call
// is what closes that attempt. An abandoned body that never returns reaches
// neither; abandon fences the attempt, so armFlushLocked and tickLocked refuse
// and a pending timer fires once and writes nothing. It is idempotent.
func (a *attempt) stopFlush() {
	a.pmu.Lock()
	a.pClosed = true
	if a.pTimer != nil {
		a.pTimer.Stop()
		a.pTimer = nil
	}
	a.pmu.Unlock()
}

// Note sets the run's status line and appends a log line. A due tick publishes
// the new line at once; one inside the throttle window is published by the
// trailing flush at the end of the window (at most one throttled progress
// write per ProgressInterval across Progress and Note; a checkpoint flush
// writes the row with the ledger besides). A run that only calls Note
// therefore writes a progress row up to once per interval, which it did not
// before; a Set followed by a Note publishes the position first and the note
// at the window's end, so a caller that sets both should use Update.
func (a *attempt) Note(msg string) {
	a.touch()
	now := a.e.now()
	a.pmu.Lock()
	a.pCurrent, a.pDirty = msg, true
	due := a.tickDueLocked(now)
	if !due {
		a.armFlushLocked(now)
	}
	a.pmu.Unlock()
	a.appendNote(msg)
	if due {
		a.tick(a.ctx)
	}
}

// appendNote appends msg to the run's log and stages its log-appended event.
func (a *attempt) appendNote(msg string) {
	line := tasks.LogLine{At: a.e.now(), Level: "info", Message: msg}
	if err := a.ledger(a.ctx, func(ctx context.Context, b *storage.Batch) error {
		seq := a.nextSeq()
		if err := a.e.runs.AppendLog(ctx, b, a.id, seq, line); err != nil {
			return err
		}
		a.e.emitLog(ctx, a.id, line, seq)
		return nil
	}); err != nil && !errors.Is(err, tasks.ErrFenced) {
		a.log.Warn("run log line not recorded", "err", err)
	}
}

// Touch is rc.Progress().Tick: the run reports it is alive without a number. It
// stamps the watchdog's input and, like a progress number, renews the run's
// stand-down holds (HEAD renewed on every UpdateProgress): a run that ticks or
// reports keeps its hold, a run that does neither loses it.
func (a *attempt) Touch() {
	a.touch()
	a.renewOnProgress()
}

// touch is liveness only (the watchdog's input). The executor's own bookkeeping
// (a write's gate, a note) stamps it without renewing a hold: the lease follows
// the run's reports and writes, not the executor's own bookkeeping.
func (a *attempt) touch() {
	a.lastReport.Store(a.e.now().UnixNano())
	a.reported.Store(true)
}

// renewOnProgress renews the run's stand-down holds from a progress report,
// at most once per markerRestage (a loop reporting every item does not take the
// executor lock or write the marker per item; the lease is minutes). A lapse is
// found and acted on by renewHolds (the run is canceled and its writer refuses),
// so only the other failure, a marker write that did not land, is reported here.
func (a *attempt) renewOnProgress() {
	now := a.e.now().UnixNano()
	last := a.lastRenew.Load()
	if now-last < int64(markerRestage) && last != 0 {
		return
	}
	if !a.lastRenew.CompareAndSwap(last, now) {
		return
	}
	if err := a.e.renewHolds(a.ctx, a); err != nil && !errors.Is(err, tasks.ErrHoldLost) {
		a.log.Warn("stand-down marker not re-staged on progress", "err", err)
	}
}

// relayLiveness stamps the watchdog's input for await: a run blocked on a
// live child. Unlike Touch it leaves reported alone, because waiting is not
// the run reporting for itself: a parent that never reported and goes quiet
// after its Await is still struck never_reported.
func (a *attempt) relayLiveness() { a.lastReport.Store(a.e.now().UnixNano()) }

// nextSeq numbers an intent or log entry: the attempt in the high half, so
// entries of different attempts never collide and none needs a stored
// counter.
func (a *attempt) nextSeq() uint64 { return uint64(a.n)<<32 | a.seq.Add(1) }

// Enqueue starts a child of this run (rc.Enqueue). The child runs as this
// run's actor, in this run's mode unless an option states one, and only
// within the reach of this run's module (permitStart, SEC2-15).
func (a *attempt) Enqueue(kind tasks.Kind, params any, opts ...tasks.StartOption) (tasks.RunRef, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return tasks.RunRef{}, fmt.Errorf("executor: enqueue %s: params: %w", kind, err)
	}
	req := tasks.StartRequest{Params: raw, Parent: a.id, Actor: a.rec.Actor, Trigger: tasks.TriggerParent}
	for _, o := range opts {
		o(&req)
	}
	// An option adjusts the child's mode, params or priority. It never
	// changes who the child runs for, which run it hangs from or how it was
	// triggered (COR-21), and it never sets the idempotency key, which only
	// the HTTP start route sets. A plan_ref is refused by prepare
	// (ErrApprovalRequired), as on every start but Approve's.
	if req.Actor != a.rec.Actor || req.Parent != a.id || req.Trigger != tasks.TriggerParent || req.IdempotencyKey != "" {
		return tasks.RunRef{}, fmt.Errorf("%w: enqueue %s: an option may not set the child's actor, parent, trigger or idempotency key", tasks.ErrNotPermitted, kind)
	}
	if _, ok := req.Mode.Mode(); !ok {
		req.Mode = tasks.ModeRequestLive
		if a.rec.Mode == tasks.ModePreview {
			req.Mode = tasks.ModeRequestPreview
		}
	}
	// A reads-only preview claims no writes, so it may not start a Live run
	// to make them (Effects.PreviewReads). Its children run in Preview, which
	// is also what an option that states no mode gives them. A Live child of a
	// ReadOnly kind is refused too: a ReadOnly run may itself enqueue Live
	// writers (a fix group does).
	if a.d.readsOnly(a.rec.Mode) && req.Mode == tasks.ModeRequestLive {
		return tasks.RunRef{}, fmt.Errorf("%w: %s enqueued a Live %s", tasks.ErrPreviewWrites, a.d.kind, kind)
	}
	info, _ := runOf(a.ctx) // the run's own context: what its starter was checked for
	var ref tasks.RunRef
	err = a.e.startLocked(a.ctx, kind, req, starter{parent: a.d, parentRun: a.id, parentOrigin: a.rec.Origin, parentInfo: info}, modeRequired, func(p prepared) error {
		return a.e.write(a.ctx, func(ctx context.Context, b *storage.Batch) error {
			var err error
			ref, err = a.e.stageStart(ctx, b, p)
			return err
		})
	})
	if err == nil {
		a.e.wakeDispatcher()
	}
	return ref, err
}

func (a *attempt) Await(ref tasks.RunRef) (tasks.Outcome, error) {
	if ref.Debounced {
		return tasks.Outcome{}, tasks.ErrAwaitDebounced
	}
	return a.e.await(a, ref.ID)
}

// StandDown takes a stand-down of key for this run (rc.StandDown). A
// reads-only preview (Effects.PreviewReads) is refused: a stand-down is an
// exclusive claim on a key, and such a run claims none.
func (a *attempt) StandDown(key tasks.Key) (tasks.Hold, error) {
	if a.d.readsOnly(a.rec.Mode) {
		return nil, fmt.Errorf("%w: %s asked for a stand-down of %s", tasks.ErrPreviewWrites, a.d.kind, key)
	}
	return a.e.standDown(a, key)
}

// LockRefs takes refs in the executor's table; the attempt releases any
// lock still held when it ends (a zombie's only when its goroutine exits).
func (a *attempt) LockRefs(ctx context.Context, refs ...entity.Ref) (func(), error) {
	start := a.e.now()
	release, err := a.e.refs.lock(ctx, a, refs)
	a.e.ins.refLockWait(a.d.kind, a.e.now().Sub(start))
	if err != nil {
		return nil, err
	}
	a.lmu.Lock()
	a.lnext++
	tok := a.lnext
	if a.locks == nil {
		a.locks = map[uint64]func(){}
	}
	a.locks[tok] = release
	a.lmu.Unlock()
	return sync.OnceFunc(func() {
		a.lmu.Lock()
		delete(a.locks, tok)
		a.lmu.Unlock()
		release()
	}), nil
}

func (a *attempt) releaseLocks() {
	a.lmu.Lock()
	ls := a.locks
	a.locks = nil
	a.lmu.Unlock()
	for _, release := range ls {
		release()
	}
}

func (a *attempt) Lane(ctx context.Context, id tasks.LaneID) (tasks.LaneLease, error) {
	ln, ok := a.e.lanes[id]
	if !ok || !containsLane(a.d.c.Lanes, id) {
		return nil, fmt.Errorf("%w: %s (kind %s)", ErrLaneNotDeclared, id, a.d.kind)
	}
	return ln.acquire(ctx)
}

func containsLane(ls []tasks.LaneID, id tasks.LaneID) bool {
	return slices.Contains(ls, id)
}

// CapWorkers applies core.tasks.kinds[kind].parallelism_cap (COR3-11).
func (a *attempt) CapWorkers(declared int) int {
	if dial, ok := a.e.config().Kinds[a.d.kind]; ok && dial.ParallelismCap > 0 {
		return min(declared, dial.ParallelismCap)
	}
	return declared
}

// AwaitUnpaused parks an item on the executor's pause gate, except in a run
// of a RunWhilePaused kind (F7-09 R24), which the pause does not hold.
func (a *attempt) AwaitUnpaused(ctx context.Context) error {
	if a.e.whilePaused[a.d.kind] {
		return nil
	}
	return a.e.awaitUnpaused(ctx)
}

func (a *attempt) AcquireCPU(ctx context.Context) (func(), error) { return a.e.cpu.acquire(ctx) }

// RenewHold renews every stand-down hold this run holds; a lost one fails
// the caller's next write (5T.3.7).
func (a *attempt) RenewHold(ctx context.Context) error { return a.e.renewHolds(ctx, a) }

// --- the per-run writer ---

// errClosed refuses a ledger write: the run is terminal, or another
// attempt or fence owns it (5T.7's closed-ledger rule).
var errClosed = errors.New("executor: ledger closed for this attempt")

// errDrop drops a bare progress tick whose fresh read shows a state change.
var errDrop = errors.New("executor: progress tick dropped")

func (a *attempt) ownsLedger(cur tasks.RunRecord) bool {
	return !cur.State.Terminal() && cur.Attempt == a.n && cur.FenceEpoch == a.fence
}

// ledger runs one ledger write (checkpoint, chunk, row mark, page, item,
// strike) through the per-run writer: re-staged on a storage conflict while
// the fresh read is non-terminal under this attempt and fence (stopping
// included), refused otherwise with tasks.ErrFenced.
func (a *attempt) ledger(ctx context.Context, stage func(ctx context.Context, b *storage.Batch) error) error {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	return a.ledgerLocked(ctx, stage)
}

func (a *attempt) ledgerLocked(ctx context.Context, stage func(ctx context.Context, b *storage.Batch) error) error {
	return a.ledgerCur(ctx, func(ctx context.Context, b *storage.Batch, _ tasks.RunRecord) error { return stage(ctx, b) })
}

// ledgerCur is ledgerLocked for a stage that needs the fresh read the closed
// ledger check made: the run as it stands in this batch, for a stage that
// publishes its view (a progress write).
func (a *attempt) ledgerCur(ctx context.Context, stage func(ctx context.Context, b *storage.Batch, cur tasks.RunRecord) error) error {
	if a.fenced.Load() {
		return tasks.ErrFenced
	}
	err := a.e.write(context.WithoutCancel(ctx), func(ctx context.Context, b *storage.Batch) error {
		cur, err := a.e.runs.Get(ctx, a.id)
		if err != nil {
			return err
		}
		if !a.ownsLedger(cur) {
			return errClosed
		}
		return stage(ctx, b, cur)
	})
	if errors.Is(err, errClosed) || errors.Is(err, tasks.ErrRunConflict) {
		return fmt.Errorf("%w: %v", tasks.ErrFenced, err)
	}
	return err
}

// tick persists the newest progress numbers: a bare tick, dropped when a
// retry's fresh read shows a state change or another attempt.
func (a *attempt) tick(ctx context.Context) {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	a.tickLocked(ctx)
}

func (a *attempt) tickLocked(ctx context.Context) {
	if a.fenced.Load() {
		return
	}
	a.pmu.Lock()
	done, total, cur, dirty := a.pDone, a.pTotal, a.pCurrent, a.pDirty
	a.pDirty = false
	a.pmu.Unlock()
	if !dirty {
		return
	}
	var first tasks.RunState
	err := a.e.write(context.WithoutCancel(ctx), func(ctx context.Context, b *storage.Batch) error {
		rec, err := a.e.runs.Get(ctx, a.id)
		if err != nil {
			return err
		}
		if first == "" {
			first = rec.State
		} else if rec.State != first {
			return errDrop
		}
		if rec.Attempt != a.n || rec.FenceEpoch != a.fence {
			return errDrop
		}
		if err := a.e.runs.Progress(ctx, b, a.id, done, total, cur); err != nil {
			return err
		}
		return a.e.emitProgress(ctx, rec, done, total, cur)
	})
	if err != nil && !errors.Is(err, errDrop) && !errors.Is(err, tasks.ErrRunConflict) {
		a.log.Warn("progress tick failed", "err", err)
	}
}

// FlushCheckpoints bypasses the periodic throttle for write-ahead journals.
func (a *attempt) FlushCheckpoints() error { return a.flushLedger(a.ctx) }

// flushLedger writes every pending checkpoint together with the newest
// progress numbers in one batch (5T.3.6: same batch as the progress record).
func (a *attempt) flushLedger(ctx context.Context) error {
	a.wmu.Lock()
	defer a.wmu.Unlock()
	a.pmu.Lock()
	pend := a.pending
	a.pending = nil
	done, total, cur := a.pDone, a.pTotal, a.pCurrent
	a.pDirty = false
	a.ckptLast = a.e.now()
	a.pmu.Unlock()
	if len(pend) == 0 {
		return nil
	}
	err := a.ledgerCur(ctx, func(ctx context.Context, b *storage.Batch, rec tasks.RunRecord) error {
		for name, v := range pend {
			if err := a.e.runs.SaveCheckpoint(ctx, b, a.id, name, v); err != nil {
				return err
			}
		}
		if err := a.e.runs.Progress(ctx, b, a.id, done, total, cur); err != nil {
			return err
		}
		return a.e.emitProgress(ctx, rec, done, total, cur)
	})
	if err != nil {
		a.pmu.Lock() // keep what did not land, unless a newer value replaced it
		if a.pending == nil {
			a.pending = map[string][]byte{}
		}
		for name, v := range pend {
			if _, newer := a.pending[name]; !newer {
				a.pending[name] = v
			}
		}
		a.pmu.Unlock()
	}
	return err
}

// strike stages one watchdog strike through the per-run writer.
func (a *attempt) strike(ctx context.Context, kind, detail string) {
	s := tasks.Strike{Kind: kind, Detail: detail, At: a.e.now()}
	if err := a.ledger(ctx, func(ctx context.Context, b *storage.Batch) error {
		return a.e.runs.Strike(ctx, b, a.id, s)
	}); err != nil {
		a.log.Warn("watchdog strike not recorded", "strike", kind, "err", err)
	}
}

// --- the attempt's life ---

// run is the attempt goroutine: body, then the terminal (or yield) CAS.
// run executes the body and commits the attempt's end. withBody is false
// when a stop (a cancel, a watchdog kill) committed while the attempt was
// claimed but not yet live: the run's context has already ended, so the
// body never starts and the attempt ends by that stop (HEAD's pickup gate:
// a run canceled there never runs). Starting it with an ended context
// would leave an uncooperative body to do all its work after the cancel.
func (a *attempt) run(withBody bool) {
	defer a.e.attemptExited(a)
	defer a.stopFlush() // also on runtime.Goexit, which skips finish (see stopFlush)
	if !withBody {
		a.finish(nil, context.Cause(a.ctx))
		return
	}
	res, err := a.body()
	a.finish(res, err)
}

func (a *attempt) body() (res json.RawMessage, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &tasks.PanicError{Value: r, Stack: debug.Stack()}
		}
	}()
	p, err := a.d.decode(a.rec.Params)
	if err != nil {
		return nil, err
	}
	rc := tasks.NewRC(a)
	if a.rec.FinishOnly {
		return a.runFinishOnly(rc, p)
	}
	switch {
	case a.d.task != nil:
		return a.d.task.Run(rc, p)
	case a.d.batch != nil:
		return a.runBatch(rc, p)
	default:
		return a.runFixer(rc, p)
	}
}

// outcome maps an attempt's return to a state (5T.3.6): by the run
// context's cause when the run was stopped, else by the error.
func (a *attempt) outcome(err error) (tasks.RunState, string) {
	cause := context.Cause(a.ctx)
	if a.ctx.Err() == nil {
		cause = nil
	}
	a.e.mu.Lock()
	stopping := a.stopping
	a.e.mu.Unlock()
	switch {
	case err == nil || errors.Is(err, tasks.ErrPreview):
		return tasks.StateSucceeded, ""
	case errors.Is(cause, tasks.ErrTimedOut):
		return tasks.StateTimedOut, reasonTimeout
	case errors.Is(cause, tasks.ErrCanceled):
		if stopping == reasonWatchdog {
			return tasks.StateCanceled, reasonWatchdog
		}
		return tasks.StateCanceled, reasonCancel
	case cause != nil && stopping == reasonCancel:
		return tasks.StateCanceled, reasonCancel // a cancel that replaced a quiesce or shutdown under way
	case errors.Is(cause, tasks.ErrShutdown):
		return tasks.StateInterrupted, reasonShutdown
	case errors.Is(cause, tasks.ErrQuiesced):
		return a.quiesceStop()
	default:
		return tasks.StateFailed, reasonError
	}
}

// finish commits the attempt's end: its pending ledger first, then one CAS
// from running/stopping under this attempt and fence. A fenced attempt (its
// grace ran out, or shutdown stamped it) writes nothing more.
func (a *attempt) finish(res json.RawMessage, err error) {
	a.stopFlush() // before the final move: no trailing flush may write after it
	if a.fenced.Load() {
		return
	}
	ctx := context.WithoutCancel(a.ctx)
	if ferr := a.flushLedger(ctx); ferr != nil && !errors.Is(ferr, tasks.ErrFenced) {
		if err == nil && a.d.c.Resume == tasks.ResumeContinue {
			err = fmt.Errorf("executor: final checkpoint write: %w", ferr)
		}
	}
	a.tick(ctx)
	// A run whose stand-down hold lapsed never ends succeeded, whatever its body
	// returned. After the lapse every write is refused, but a body may swallow a
	// refusal and return nil (a per-item loop that counts a refused item and goes
	// on), and a run whose lapse only hit its last items would then be recorded as
	// done. HEAD ends such a run failed: ScanStandDownHold.Finish returns
	// errors.Join(ErrScanStandDownLost, runErr) whenever the lease lapsed, which is
	// an error even when runErr is nil (registry/scan_standdown_hold.go:220-226),
	// and a refused write flagged on an item fails the run however the item
	// returned (registry/batch_runner.go:885-888). The run keeps its writes; the
	// error names the lapse, and outcome maps the cause to failed.
	if (err == nil || errors.Is(err, tasks.ErrPreview)) && a.ctx.Err() != nil && errors.Is(context.Cause(a.ctx), tasks.ErrHoldLost) {
		err = fmt.Errorf("executor: the run's stand-down hold lapsed before it finished, and any write it made after the lapse was refused: %w", tasks.ErrHoldLost)
	}
	state, reason := a.outcome(err)
	yield := errors.Is(err, tasks.ErrContinueInPlace) && a.ctx.Err() == nil
	if state == tasks.StateInterruptedQuiesced && !a.e.keyHeld(a.key) {
		state, reason = tasks.StateQueued, "" // the hold was released while this attempt wound down
	}
	a.pmu.Lock()
	done, total, current := a.pDone, a.pTotal, a.pCurrent
	a.pmu.Unlock()
	out, mErr := a.commitEnd(ctx, endDecision{state: state, reason: reason, yield: yield, res: res, err: err,
		done: done, total: total, current: current})
	if mErr == nil && yield && out.State == tasks.StateQueued {
		a.e.ins.yielded(a.d.kind)
	}
}

// yieldNext is ErrContinueInPlace (5T.3.6): re-queued under the same run ID
// (the next attempt gets a fresh Timeout) when the kind resumes with
// ResumeContinue and this attempt both reported progress past its starting
// point and checkpointed; failed otherwise, with the missing proof named
// (HEAD continue_in_place.go's rule), and failed once core.tasks.max_yields
// consecutive yields are reached.
func (a *attempt) yieldNext(cur, next tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
	ev := tasks.RunEvent{Event: "yield"}
	var missing []string
	if !a.progressed.Load() {
		missing = append(missing, "reported no progress past its starting point")
	}
	if !a.ckptd.Load() {
		missing = append(missing, "did not checkpoint")
	}
	switch {
	case a.d.c.Resume != tasks.ResumeContinue:
		next.State, next.Reason, next.Finished = tasks.StateFailed, "yield_not_continue", a.e.now()
		next.Error = fmt.Sprintf("tasks: continue in place is honoured only for ResumeContinue (this kind resumes %s)", a.d.c.Resume)
		ev.Event = "fail"
	case len(missing) > 0:
		next.State, next.Reason, next.Finished = tasks.StateFailed, "yield_without_progress", a.e.now()
		next.Error = "tasks: yielded to continue in place, but the attempt " + strings.Join(missing, " and ")
		ev.Event = "fail"
	case cur.Yields+1 > a.e.config().MaxYields:
		next.State, next.Reason, next.Finished = tasks.StateFailed, "max_yields", a.e.now()
		next.Error = fmt.Sprintf("tasks: %d consecutive yields reached core.tasks.max_yields", cur.Yields)
		ev.Event = "fail"
	default:
		next.State, next.Reason = tasks.StateQueued, ""
		next.Yields = cur.Yields + 1
	}
	ev.Reason = next.Reason
	return next, ev, nil
}

// errText is a run's stored error text.
func errText(err error) string {
	if err == nil {
		return ""
	}
	if pe, ok := errors.AsType[*tasks.PanicError](err); ok {
		return "panic: " + fmt.Sprint(pe.Value)
	}
	return err.Error()
}

// supervise watches an attempt for a stop that its body does not honour:
// once the run context ends (cancel, timeout, quiesce, watchdog) it waits
// the contract's grace, then abandons the attempt (fence revoked, the row
// ended, the goroutine counted a zombie until it exits). A shutdown stop is
// the shutdown path's.
func (a *attempt) supervise() {
	defer a.e.bg.Done()
	var report <-chan time.Time
	if !a.d.c.Background {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		report = ticker.C
	}
watch:
	for {
		select {
		case <-a.done:
			return
		case <-a.ctx.Done():
			break watch
		case <-a.e.bgCtx.Done():
			return
		case <-report:
			a.pmu.Lock()
			done, total := a.pDone, a.pTotal
			a.pmu.Unlock()
			// Do not call Note here. Only the body may reset the watchdog.
			a.appendNote(fmt.Sprintf("Running for %s", a.e.now().Sub(a.start).Round(time.Second)) + progressCounts(done, total))
		}
	}
	cause := context.Cause(a.ctx)
	if errors.Is(cause, tasks.ErrShutdown) {
		return
	}
	t := time.NewTimer(a.d.grace)
	defer t.Stop()
	select {
	case <-a.done:
		return
	case <-a.e.bgCtx.Done():
		return
	case <-t.C:
	}
	state, reason := a.outcome(cause)
	a.e.abandon(a, state, reason)
}

func progressCounts(done, total int) string {
	if total > 0 {
		return fmt.Sprintf(" (%d/%d)", done, total)
	}
	if done > 0 {
		return fmt.Sprintf(" (%d done)", done)
	}
	return ""
}
