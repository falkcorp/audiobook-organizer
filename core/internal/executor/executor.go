// file: core/internal/executor/executor.go
// guid: a39876a5-3dce-4f6d-9003-f07fdeb8a28d

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// retryAttempts bounds WriteRuns' RetryOnConflict (5T.7: bounded, jittered).
const retryAttempts = 8

// moveAttempts bounds how often a move re-reads after its staging read
// raced another commit (ErrRunConflict from Transition while the edit's
// own fresh read still accepts the run).
const moveAttempts = 3

// def is one registered definition with its shape defaults resolved.
type def struct {
	kind     tasks.Kind
	module   string
	shape    tasks.Shape
	c        tasks.Common
	par      tasks.Parallelism
	key      tasks.Key
	timeout  time.Duration
	progTO   time.Duration
	grace    time.Duration
	never    bool // Uninterruptible
	readOnly bool
	writes   []entity.Ref
	perItem  []entity.Ref // Effects.PerItem: kind-wide writes made only under item ref locks

	// previewKey is the key a Preview run holds in place of key when the
	// definition declares Effects.PreviewReads (tasks.PreviewKeyOf); "" when
	// it does not, and every run holds key.
	previewKey tasks.Key

	decode func(json.RawMessage) (any, error)
	task   *tasks.TaskSpec[any, json.RawMessage]
	batch  *tasks.BatchSpec[any, any, json.RawMessage]
	fixer  *tasks.FixerSpec[any, any]
}

// readsOnly reports whether a run of d in mode m claims only reads at
// dispatch: a Preview run of a definition that declares Effects.PreviewReads.
// Such a run has no dispatch write set (no Subjects call, no ID subject held)
// and holds the preview key in place of the ConcurrencyKey.
func (d *def) readsOnly(m tasks.Mode) bool { return d.previewKey != "" && m == tasks.ModePreview }

// keyFor is the ConcurrencyKey a run of d in mode m holds: the preview key
// for a reads-only run (readsOnly), else the definition's key.
func (d *def) keyFor(m tasks.Mode) tasks.Key {
	if d.readsOnly(m) {
		return d.previewKey
	}
	return d.key
}

// erased is the hidden method core/tasks' Definition implementation
// offers this package (core/tasks/erased.go).
type erased interface {
	ExecutorRunners() (decode func(json.RawMessage) (any, error),
		task *tasks.TaskSpec[any, json.RawMessage], batch *tasks.BatchSpec[any, any, json.RawMessage], fixer *tasks.FixerSpec[any, any])
}

// coreModule is the module prefix of core's own kinds.
const coreModule = "core"

// Shape default timeouts (5T.3.6; HEAD's definition.go defaults).
const (
	defaultTaskTimeout  = 30 * time.Minute
	defaultBatchTimeout = 24 * time.Hour
	defaultFixerTimeout = 6 * time.Hour
)

func newDef(d tasks.Definition) (*def, error) {
	if probs := tasks.Problems(d); len(probs) > 0 {
		return nil, errors.Join(probs...)
	}
	r, ok := d.(erased)
	if !ok {
		return nil, fmt.Errorf("executor: %s: definition offers no runners", d.Kind())
	}
	c := tasks.CommonOf(d)
	x := &def{kind: d.Kind(), module: d.Kind().Module(), shape: d.Shape(), c: c, par: tasks.ParallelismOf(d)}
	x.decode, x.task, x.batch, x.fixer = r.ExecutorRunners()
	if x.task == nil && x.batch == nil && x.fixer == nil {
		return nil, fmt.Errorf("executor: %s: definition has no body", x.kind)
	}
	x.key = c.ConcurrencyKey
	if x.key == "" {
		x.key = tasks.Key(x.kind)
	}
	// 5T.3.4: a module may use keys in its own namespace and in core.
	if m := x.key.Module(); m != x.module && m != coreModule {
		return nil, fmt.Errorf("executor: %s: ConcurrencyKey %q is outside the module's namespace and core", x.kind, x.key)
	}
	x.previewKey = tasks.PreviewKeyOf(x.kind, c)
	if m := x.previewKey.Module(); x.previewKey != "" && m != x.module && m != coreModule {
		return nil, fmt.Errorf("executor: %s: PreviewKey %q is outside the module's namespace and core", x.kind, x.previewKey)
	}
	// PrioritySystem is core-only (the kernel's registration rule, 05-tasks
	// 5T.3.1): the constructor bounds the range, not who may use it.
	if c.Guaranteed && x.module != coreModule {
		return nil, fmt.Errorf("executor: %s: a module kind may not be Guaranteed", x.kind)
	}
	if c.Priority == tasks.PrioritySystem && x.module != coreModule {
		return nil, fmt.Errorf("executor: %s: %w: a module kind may not default to PrioritySystem", x.kind, ErrInvalidPriority)
	}
	// Background is core-only too (the kernel's registration rule).
	if c.Background && x.module != coreModule {
		return nil, fmt.Errorf("executor: %s: a module kind may not be Background", x.kind)
	}
	x.timeout = c.Timeout
	if x.timeout == 0 {
		switch x.shape {
		case tasks.ShapeBatch:
			x.timeout = defaultBatchTimeout
		case tasks.ShapeFixer:
			x.timeout = defaultFixerTimeout
		default:
			x.timeout = defaultTaskTimeout
		}
	}
	x.progTO = c.ProgressTimeout
	if x.progTO == 0 {
		x.progTO = max(x.timeout/6, time.Minute)
	}
	switch {
	case c.Cancel.IsUninterruptible():
		x.never, x.grace = true, c.Cancel.Budget()
	case c.Cancel.Grace() > 0:
		x.grace = c.Cancel.Grace()
	default:
		x.grace = tasks.DefaultCancelGrace
	}
	x.readOnly = c.Effects.IsReadOnly()
	x.writes = c.Effects.WriteSet()
	x.perItem = c.Effects.PerItemSet()
	return x, nil
}

// executor is tasks.Executor. Every field is per instance (R5).
type executor struct {
	opts     Options
	cfg      atomic.Pointer[Config]
	log      *slog.Logger
	now      func() time.Time
	runs     tasks.RunStore
	newBatch func() *storage.Batch
	idem     *taskstore.Store
	batchMax func() int64 // the store's enforced batch limit (Keyspace.MaxBatchBytes); nil without a Keyspace
	defs     map[tasks.Kind]*def
	heldMods map[string]bool
	heldKind map[tasks.Kind]string
	starts   map[string][]tasks.Kind         // module -> TaskStarts
	floors   map[tasks.Kind]rbac.Requirement // Options.StartCoRequirements (floor.go)
	lanes    map[tasks.LaneID]*lane
	cpu      *cpuBudget
	refs     *refTable
	ins      *instruments
	pub      *publisher // nil: Options.Events and the test sink are both unset
	// deb is the debounce window engine's state (debounce.go); it has no kind,
	// and the goroutine is not started, unless a definition declares Debounce.
	deb *debouncer
	// whilePaused are Options.RunWhilePaused: kinds the pause gate does not
	// hold (F7-09 R24, dispatch.go gate and attempt.AwaitUnpaused). Built once
	// in New and never written after, so it is read without e.mu.
	whilePaused map[tasks.Kind]bool
	// flushStart is the one seam that says who a debounce flush's run is
	// (debounce.go): flushRunStart unless a test replaced it.
	flushStart flushStarter
	// outboxTargets is the ConsumeIntoTask target set the kernel bound once at
	// P7 (BindOutboxTargets); nil until then, and never replaced.
	outboxTargets atomic.Pointer[map[tasks.Kind]struct{}]

	startMu sync.Mutex // serialises dedupe-folding starts (taken before WriteRuns)
	folds   foldViews  // StartIn's per-batch reads of the queue (fold_view.go)

	mu      sync.Mutex
	running map[tasks.RunID]*attempt
	zombies map[string]int
	paused  bool
	gateCh  chan struct{} // closed and replaced when the pause gate changes
	// guard is the live Guaranteed attempt that holds everything else, nil when
	// none runs (guaranteed.go).
	guard     *attempt
	holds     map[tasks.Key]*standHold
	markerGen map[tasks.Key]uint64 // newest marker decision per stand-down key (markerTicketLocked)
	markerMu  sync.Mutex           // serializes marker writes (writeMarkers); taken before mu, never under it
	bootQuiet map[tasks.RunID]bool // quiesced by a marker that survived a crash: not resumed this boot
	waiting   map[string]bool      // Ready sets with a live waiter
	deferred  map[tasks.RunID]string
	subjFail  map[tasks.RunID]bool     // queued runs whose Subjects failure was logged (subjectsFallback)
	pass      uint64                   // the dispatch pass in progress (beginPass); passes are serial
	left      map[tasks.RunID]uint64   // runs that went terminal, by the pass in progress then; pruned at the next pass
	passHeld  map[tasks.RunID]*attempt // e.running as the pass in progress opened (beginPass): exits during a pass free nothing until the next
	waits     map[tasks.RunID]wait     // the last dispatch pass's deferrals; replaced whole, never mutated once set
	heldCount map[string]int64         // unfinished held runs by module, as of the resume sweep
	termCh    chan struct{}            // closed and replaced on every terminal transition
	shutting  bool
	runCalled bool
	shutDone  bool
	bgCtx     context.Context
	bgStop    context.CancelFunc
	bg        sync.WaitGroup
	wake      chan struct{}

	// unended holds the runs whose decided end storage refused at every rung
	// (end_hold.go), under mu.
	unended map[tasks.RunID]*endIntent
}

// New builds an executor. It registers opts.Definitions (a definition with
// problems, a duplicate kind, or a ConcurrencyKey outside its module's
// namespace and core fails it) and creates the instruments unless
// InstrumentsOff. It starts nothing: Run does.
func New(opts Options) (tasks.Executor, error) {
	if err := opts.fill(); err != nil {
		return nil, err
	}
	cfg := opts.Config.withDefaults()
	e := &executor{
		opts: opts, log: opts.Logger, now: opts.Now, runs: opts.Stores.Runs, newBatch: opts.NewBatch,
		defs: map[tasks.Kind]*def{}, heldMods: map[string]bool{}, heldKind: map[tasks.Kind]string{},
		starts: map[string][]tasks.Kind{}, lanes: map[tasks.LaneID]*lane{},
		cpu: newCPUBudget(cfg.CPUSlots), refs: newRefTable(),
		running: map[tasks.RunID]*attempt{}, zombies: map[string]int{}, holds: map[tasks.Key]*standHold{}, markerGen: map[tasks.Key]uint64{},
		bootQuiet: map[tasks.RunID]bool{}, waiting: map[string]bool{}, deferred: map[tasks.RunID]string{}, subjFail: map[tasks.RunID]bool{}, unended: map[tasks.RunID]*endIntent{}, left: map[tasks.RunID]uint64{},
		heldCount: map[string]int64{},
		termCh:    make(chan struct{}), gateCh: make(chan struct{}), wake: make(chan struct{}, 1),
	}
	e.cfg.Store(&cfg)
	e.bgCtx, e.bgStop = context.WithCancel(context.Background())
	if opts.Keyspace != nil {
		e.idem = taskstore.New(*opts.Keyspace)
		e.batchMax = opts.Keyspace.MaxBatchBytes
	}
	for _, d := range opts.Definitions {
		if d == nil {
			return nil, errors.New("executor: nil definition")
		}
		x, err := newDef(d)
		if err != nil {
			return nil, err
		}
		if _, dup := e.defs[x.kind]; dup {
			return nil, fmt.Errorf("executor: kind %s registered twice", x.kind)
		}
		e.defs[x.kind] = x
	}
	for _, m := range opts.Manifests {
		e.starts[m.Module] = slices.Clone(m.TaskStarts)
		if !m.Enabled {
			e.heldMods[m.Module] = true
			for _, k := range m.TaskLedger {
				e.heldKind[k] = m.Module
			}
		}
	}
	if err := e.checkEnqueues(); err != nil {
		return nil, err
	}
	if err := checkFloors(opts.StartCoRequirements, e.defs); err != nil {
		return nil, err
	}
	e.floors = maps.Clone(opts.StartCoRequirements)
	whilePaused, err := pauseExempt(opts.RunWhilePaused, e.defs)
	if err != nil {
		return nil, err
	}
	e.whilePaused = whilePaused
	e.deb = newDebouncer(e.defs)
	e.flushStart = opts.flushStart
	if e.flushStart == nil {
		e.flushStart = e.flushRunStart
	}
	for _, l := range opts.Lanes {
		e.lanes[l.ID] = newLane(l)
	}
	switch {
	case opts.sink != nil:
		e.pub = newPublisher(opts.sink, e.log)
	case opts.Events != nil:
		e.pub = newPublisher(busSink(opts.Events), e.log)
	}
	if !opts.InstrumentsOff {
		ins, err := newInstruments(opts.Metrics, e)
		if err != nil {
			return nil, err
		}
		e.ins = ins
	}
	return e, nil
}

// checkEnqueues is registration's check of Common.Enqueues: every target is
// registered (or held, its module disabled: its definition is simply absent this
// boot), and is a kind of the declaring module or listed in that module's
// manifest TaskStarts, the reach rule an rc.Enqueue of it would face anyway
// (moduleReach). A declaration the executor could never honour is a boot failure,
// not a refusal at the first run.
func (e *executor) checkEnqueues() error {
	var probs []error
	for _, k := range slices.Sorted(maps.Keys(e.defs)) {
		d := e.defs[k]
		for _, t := range d.c.Enqueues {
			if _, ok := e.defs[t]; !ok && !e.held(t) {
				probs = append(probs, fmt.Errorf("executor: %s declares Enqueues %s, which is not registered", k, t))
				continue
			}
			if t.Module() != d.module && !slices.Contains(e.starts[d.module], t) {
				probs = append(probs, fmt.Errorf("executor: %s declares Enqueues %s, a kind of module %s that module %s does not list in TaskStarts", k, t, t.Module(), d.module))
			}
		}
	}
	return errors.Join(probs...)
}

func (e *executor) config() Config { return *e.cfg.Load() }

// held reports whether kind's runs are held: its module is disabled, or a
// disabled manifest's TaskLedger lists it (5T.3.11).
func (e *executor) held(kind tasks.Kind) bool {
	if _, ok := e.heldKind[kind]; ok {
		return true
	}
	return e.heldMods[kind.Module()]
}

// view is a record's read model with Held and the deferral fields computed
// (never stored). It leaves BlockedBy blank: the blocking run's ID may be shown
// only to a caller who may view the blocker's kind, which view cannot know, so
// every path that has a caller goes through viewAs and anything that does not
// (OnTerminal, an event projection) can never carry the ID.
func (e *executor) view(r tasks.RunRecord) tasks.RunView {
	v, _ := e.viewWith(r)
	return v
}

// viewWith is view plus the run's wait record, for viewAs.
func (e *executor) viewWith(r tasks.RunRecord) (tasks.RunView, wait) {
	v := r.RunView
	v.Held = e.held(r.Kind)
	v.EndHeld = e.endHeld(r)
	var w wait
	if r.State == tasks.StateQueued {
		var ok bool
		if w, ok = e.waitsNow()[r.ID]; ok {
			v.Deferred, v.DeferredSince = w.reason, w.since
		}
	}
	return v, w
}

// viewAs is view for a caller: BlockedBy is the blocking run's ID only when who
// may view the blocker's kind (viewer.may, the rule Get and Runs apply to a run
// itself). Deferred and DeferredSince describe the caller's own run, which Get
// and Runs already established they may see, so they stay. A run the caller
// may not view as a blocker still reads as deferred, with no one named: the
// ID, and through it the existence and timing of another kind's run, is not
// the caller's to learn. A nil who is the unauthenticated-internal caller and
// may lets it through, as it does for the run itself.
func (e *executor) viewAs(who *viewer, r tasks.RunRecord) tasks.RunView {
	v, w := e.viewWith(r)
	if w.blocker.id != "" && who.may(w.blocker.kind) {
		v.BlockedBy = w.blocker.id
	}
	return v
}

// stageKey marks a WriteRuns stage's context (nested detection).
type stageKey struct{}

// WriteRuns implements tasks.Stager/Executor.WriteRuns (5T.3.10, 5T.7): a
// fresh batch per attempt, stage, then Commit(storage.Sync), all under
// storage.RetryOnConflict. Nested inside another stage it returns
// tasks.ErrWriteRunsNested and runs nothing.
func (e *executor) WriteRuns(ctx context.Context, open func() *storage.Batch, stage func(ctx context.Context, b *storage.Batch) error) error {
	if ctx.Value(stageKey{}) != nil {
		return tasks.ErrWriteRunsNested
	}
	if open == nil || stage == nil {
		return errors.New("executor: WriteRuns needs open and stage")
	}
	sctx := context.WithValue(ctx, stageKey{}, true)
	return storage.RetryOnConflict(ctx, retryAttempts, func(ctx context.Context) (err error) {
		b := open()
		if b == nil {
			return errors.New("executor: WriteRuns: open returned a nil batch")
		}
		defer func() { err = errors.Join(err, b.Close()) }() // idempotent; a no-op after Commit
		// Each attempt gets its own collector of the task events its stage
		// emits (publish.go): they are published only if this attempt's batch
		// commits, and a retry starts from none.
		stageCtx := sctx
		var pend *pending
		if e.pub != nil {
			pend = e.pub.newPending()
			stageCtx = context.WithValue(sctx, pendingKey{}, pend)
		}
		if err := stage(stageCtx, b); err != nil {
			pend.discardIf()
			return err
		}
		if err := e.commit(ctx, b); err != nil {
			pend.discardIf()
			return err
		}
		pend.commitIf()
		return nil
	})
}

// commit is WriteRuns' Commit(storage.Sync), inside Options.CommitRegion
// when one is set (the crash-matrix kit's label for the executor's run
// writes).
func (e *executor) commit(ctx context.Context, b *storage.Batch) error {
	if e.opts.CommitRegion != nil {
		exit := e.opts.CommitRegion()
		defer exit()
	}
	return b.Commit(ctx, storage.Sync)
}

// write is WriteRuns over the executor's own batch opener.
func (e *executor) write(ctx context.Context, stage func(ctx context.Context, b *storage.Batch) error) error {
	return e.WriteRuns(ctx, e.newBatch, stage)
}

// editFunc decides a move from the run's fresh read: the next record and
// the event naming it, or an error that refuses the move.
type editFunc func(cur tasks.RunRecord) (next tasks.RunRecord, ev tasks.RunEvent, err error)

// move is the one CAS transition path (5T.7): inside WriteRuns it re-reads
// the run, lets edit decide from that read, stages Transition with the read
// as want, appends the event, stages extra and, for a transition into a
// terminal state, Options.OnTerminal in the same batch. A storage conflict
// re-stages everything from a fresh read; a refused edit or a lost want
// (ErrRunConflict) stops.
//
// When OnTerminal returns an error, that batch (and whatever the hook staged
// into it) is discarded and the transition is staged once more without the
// hook, with a notify_failed event and an error line in the run's log; the
// error is also logged. A run therefore always reaches its terminal state:
// a crash still commits both or neither, and a failing hook loses only its
// notification, recorded on the run.
func (e *executor) move(ctx context.Context, id tasks.RunID, edit editFunc,
	extra func(ctx context.Context, b *storage.Batch, next tasks.RunRecord) error) (tasks.RunRecord, error) {
	var out, prev tasks.RunRecord
	var notifyErr error // OnTerminal's error: stage the terminal transition without the hook
	var err error
	for try := 0; try < moveAttempts; try++ {
		err = e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
			cur, err := e.runs.Get(ctx, id)
			if err != nil {
				return err
			}
			next, ev, err := edit(cur)
			if err != nil {
				return err
			}
			if next.State.Terminal() {
				next.FinishOnly = false // the marker lives only while the finish is still to run
			}
			terminal := next.State.Terminal() && !cur.State.Terminal()
			next.Seq.Event = cur.Seq.Event + 1
			if terminal && notifyErr != nil {
				next.Seq.Event++ // the notify_failed event follows the transition's
			}
			ev.From, ev.To, ev.Attempt, ev.FenceEpoch = cur.State, next.State, next.Attempt, next.FenceEpoch
			if ev.At.IsZero() {
				ev.At = e.now()
			}
			want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
			if err := e.runs.Transition(ctx, b, id, want, next); err != nil {
				return err
			}
			// edit decided from cur, a read outside the batch, and
			// Transition's guarded read checks only state, attempt and
			// fence. A move committed in between that left those alone (a
			// cancel replacing a quiesce changes only the reason) shows as a
			// newer event sequence: decide again from a fresh read instead
			// of committing a record built from the stale one (5T.7, R7-3).
			if again, err := e.runs.Get(ctx, id); err != nil {
				return err
			} else if again.Seq.Event != cur.Seq.Event {
				return fmt.Errorf("%w: run %s moved while this transition was staged", tasks.ErrRunConflict, id)
			}
			if err := e.runs.AppendEvent(ctx, b, id, cur.Seq.Event+1, ev); err != nil {
				return err
			}
			if extra != nil {
				if err := extra(ctx, b, next); err != nil {
					return err
				}
			}
			// Reserve the first and third-last sequence slots for lifecycle
			// lines. The last two hold cascade and notification failures. Stage with the
			// transition so a lost race cannot announce the wrong outcome.
			if def := e.defs[next.Kind]; def != nil && !def.c.Background && (terminal || ev.Event == "claim") {
				seq := uint64(next.Attempt) << 32
				msg := fmt.Sprintf("Started %s (attempt %d)", next.Kind, next.Attempt)
				if terminal {
					seq |= math.MaxUint32 - 2
					msg = fmt.Sprintf("%s: %s", next.Kind, next.State) + progressCounts(next.Done, next.Total)
				}
				line := tasks.LogLine{At: ev.At, Level: "info", Message: msg}
				if err := e.runs.AppendLog(ctx, b, id, seq, line); err != nil {
					return err
				}
				e.emitLog(ctx, id, line, seq)
			}
			switch {
			case terminal && notifyErr != nil:
				if err := e.stageNotifyFailed(ctx, b, next, notifyErr); err != nil {
					return err
				}
			case terminal && e.opts.OnTerminal != nil:
				if err := e.opts.OnTerminal(ctx, b, e.view(next)); err != nil {
					return notifyError{fmt.Errorf("executor: OnTerminal: %w", err)}
				}
			}
			e.emitMove(ctx, next, terminal)
			prev, out = cur, next
			return nil
		})
		var ne notifyError
		if notifyErr == nil && errors.As(err, &ne) && ctx.Err() == nil {
			notifyErr = ne.error
			e.log.Error("task notification failed; the run ends without it", "run", id, "error", notifyErr)
			try-- // the hook's failure is not a storage conflict: it spends no attempt
			continue
		}
		var r refusal
		if !errors.Is(err, tasks.ErrRunConflict) || errors.As(err, &r) {
			break
		}
	}
	if err != nil {
		return tasks.RunRecord{}, err
	}
	e.moved(prev, out)
	return out, nil
}

// notifyError is Options.OnTerminal's error inside move's batch.
type notifyError struct{ error }

func (n notifyError) Unwrap() error { return n.error }

// eventNotifyFailed is the event move appends when OnTerminal failed and the
// terminal transition committed without its notification.
const eventNotifyFailed = "notify_failed"

// stageNotifyFailed records on the run that its terminal transition
// committed without OnTerminal's notification: a notify_failed event after
// the transition's, and an error line in the run's log, numbered last in the
// attempt's log page (the attempt's own lines count up from 1).
func (e *executor) stageNotifyFailed(ctx context.Context, b *storage.Batch, next tasks.RunRecord, cause error) error {
	ev := tasks.RunEvent{From: next.State, To: next.State, Event: eventNotifyFailed,
		Attempt: next.Attempt, FenceEpoch: next.FenceEpoch, At: e.now()}
	if err := e.runs.AppendEvent(ctx, b, next.ID, next.Seq.Event, ev); err != nil {
		return err
	}
	line := tasks.LogLine{At: ev.At, Level: "error", Message: "the run's terminal notification was not sent: " + cause.Error()}
	seq := uint64(next.Attempt)<<32 | math.MaxUint32
	if err := e.runs.AppendLog(ctx, b, next.ID, seq, line); err != nil {
		return err
	}
	e.emitLog(ctx, next.ID, line, seq)
	return nil
}

// errStale is an edit's refusal: the fresh read is not a run this move
// applies to. It wraps tasks.ErrRunConflict.
func errStale(cur tasks.RunRecord, why string) error {
	return refusal{fmt.Errorf("%w: run %s is %s (attempt %d, fence %d): %s", tasks.ErrRunConflict, cur.ID, cur.State, cur.Attempt, cur.FenceEpoch, why)}
}

// refusal is an edit's own refusal; move does not re-read after one, since
// the fresh read already said no.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

// moved runs after a committed transition: terminal broadcast, metrics,
// dispatcher wake.
func (e *executor) moved(prev, next tasks.RunRecord) {
	if next.State != tasks.StateRunning && next.State != tasks.StateStopping {
		// The run left the states a held end applies to: the end it waited for
		// committed, or another writer's did. A move that leaves it running or
		// stopping settles nothing: a Cancel rewriting stopping{quiesce} to
		// {cancel} on an abandon-held row whose zombie is still registered
		// would otherwise drop the only record that the row still has to be
		// ended (nothing else will: the attempt is fenced).
		e.dropHeldEnd(next.ID)
	}
	if next.State.Terminal() && !prev.State.Terminal() {
		e.mu.Lock()
		close(e.termCh)
		e.termCh = make(chan struct{})
		delete(e.deferred, next.ID)
		e.left[next.ID] = e.pass
		e.mu.Unlock()
		e.ins.runEnded(next)
	}
	e.wakeDispatcher()
}

// termSignal is closed at the next terminal transition.
func (e *executor) termSignal() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.termCh
}

func (e *executor) wakeDispatcher() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
