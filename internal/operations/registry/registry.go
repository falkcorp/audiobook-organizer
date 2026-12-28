// file: internal/operations/registry/registry.go
// guid: f6a7b8c9-d0e1-2f3a-4b5c-6d7e8f9a0b1c

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/mediacore/lifecycle"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/audiobook-organizer/internal/operations/state"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/oklog/ulid/v2"
)

// ErrOpNotFound is returned by Cancel when opID has no live handle and no
// queued DB row to mark canceled — i.e. the registry has never heard of it
// (already terminal, or never existed). Callers must not treat this the
// same as a successful cancel: distinguish "nothing to cancel" from
// "cancelled" with errors.Is(err, ErrOpNotFound).
var ErrOpNotFound = errors.New("registry: operation not found")

// ErrOpActive is returned by Discard when the row is still owned by the
// scheduler — queued, running, waiting on dependencies, or held by a live
// in-process run handle. Such a row must be cancelled first; deleting it out
// from under a worker would lose the run or leave the worker writing to a key
// nothing reads. errors.Is(err, ErrOpActive) → HTTP 409.
var ErrOpActive = errors.New("registry: operation is still active; cancel it first")

// Registry is the central in-memory and DB-backed object that owns every
// OperationDef, dispatches runs, enforces policies, and routes events.
type Registry struct {
	mu   sync.RWMutex
	defs map[string]OperationDef
	// defsPersisted is set by Start once it has written every registered def
	// to op_definitions_v2; a def registered after that is written by
	// RegisterOp itself. Before Start nothing is written, so building the
	// registry (books' P6 constructor, which registers every op) writes
	// nothing (05-storage §5S.4 step 12). Under mu.
	defsPersisted bool
	// v3defs holds the ops.Definition of every def registered through the v3
	// adapter (v3_adapter.go Register), under r.mu, so Catalog can return
	// native defs as authored rather than re-wrapped.
	v3defs map[string]ops.Definition
	// aliases maps each former (renamed) def ID to its canonical ID. Written
	// only by RegisterOp via copy-and-swap; read lock-free. See aliases.go.
	aliases         atomic.Pointer[aliasTable]
	running         map[string]*runHandle // opID → handle
	pluginRunning   map[string]int        // plugin → count of running ops
	pluginMax       map[string]int        // plugin → max_concurrent (0 = unlimited)
	concurrencyKeys map[string]string     // key → opID of holder
	// externalWrites are write-sets held by callers that write outside the
	// dispatcher (HoldWriteSet): holder id → claim. Under mu. Never part of
	// running, so nothing that walks running ops sees one.
	externalWrites map[string]externalWriteHold
	// writeSetDeferred dedupes the Gate-3b deferral log line: queued opID →
	// running opID last logged as blocking it. Dispatcher-goroutine-private
	// (only dispatchCycle and its helpers touch it), so it is NOT guarded by
	// mu; pruned every cycle against the live queued set.
	writeSetDeferred map[string]string
	nextRun          chan *queuedRun
	dispatch         chan struct{}
	store            database.OpsV2Store
	// runs is the v3 run-state surface, for what v2 vocabulary cannot express
	// (a stopping zombie, a requeue successor, the boot sweep); 05-PR4. Nil
	// when the store has none, which every v3 path reads as "no v3 record"
	// (getRunV3). Resolved from store in NewWithOptions; see runStateV3.
	runs runStateV3
	// warmupGate holds non-exempt ops back while the store warms (dispatcher.go);
	// warmupHeld remembers each held row's pre-hold message, under warmupMu.
	warmupGate       WarmupGate
	warmupMu         sync.Mutex
	warmupHeld       map[string]database.OperationV2Row
	bus              Bus // may be nil; wired in UOS-06
	activityRecorder ActivityRecorder
	// activityMirror is the same object as activityRecorder when one is set,
	// held by its concrete type so Shutdown can stop its drain goroutine.
	activityMirror *activityMirror
	logger         *slog.Logger
	workers        int
	abandoned      *abandonedTracker
	// retryMu serializes the paths that read a persisted row and then write
	// its next status: the runtime same-row re-queue paths (RetryInterrupted,
	// resumeQuiescedOp) and Cancel's row loop (cancelByRow). Without it two of
	// them could read the same interrupted row and each write over the other
	// (a re-queue flip landing after a cancel, or the second flip landing
	// after the dispatcher already moved the row to running). The dispatcher,
	// the workers and the deps scheduler do NOT take it, so every write
	// cancelByRow makes is a compare-and-set from the status it read (see
	// cancelByRow).
	retryMu sync.Mutex
	// evidenceWarn logs, once per Registry, that a Live v3 Writer was built
	// without the reads a resumed Fixer's apply markers need (newV3Writer).
	evidenceWarn sync.Once
	// admitLocks holds one *sync.Mutex per def id (see admissionLock). It
	// serializes every "is another run of this def active?" check with the
	// write that makes a run active: EnqueueOp's dedupe → insert, and
	// RetryInterrupted's same-def check → re-queue. Without it a scheduled
	// enqueue could list the active set while a retried row was still
	// interrupted, miss it, and insert a second queued run.
	admitLocks sync.Map

	// ops records the OTel run metrics (internal/opsmetrics). Never nil.
	ops *opsmetrics.Recorder
	// inflightUnreg unregisters this registry's ops.inflight / ops.progress_age
	// callback, and zombieUnreg its ops.zombies source; both set by Start and
	// cleared by Shutdown. Guarded by inflightMu, NOT mu: registering calls
	// into the OTel SDK, which takes its pipeline lock, and the SDK runs the
	// callback (which takes mu.RLock) under that same pipeline lock. Holding
	// mu across the registration would be the inverse lock order.
	inflightMu    sync.Mutex
	inflightUnreg func()
	zombieUnreg   func()

	// onCore, when set (SetTasksOnCore, before Start), means ABO's runs live in
	// core's task store (the F5-18 tasks flip): EnqueueOp starts the def's
	// native kind through it and writes nothing, Start launches no dispatcher,
	// resume or batch reload, and no def is written to op_definitions_v2. Every
	// one of those writes lands in a family the flip retired. Atomic: set
	// before Start, and a test may wrap it while the server runs.
	onCore atomic.Pointer[StartForward]

	// shuttingDown is flipped at the top of Shutdown so the abandoned-run
	// watchdog in executeRun stops spawning replacement workers. Without
	// this flag the watchdog respawns a worker right as bgCtx is being
	// canceled — the new worker's runs then race against database.Close()
	// and panic with "pebble: closed".
	shuttingDown atomic.Bool

	// depsScheduler is the optional dependency-scheduling coordinator.
	// Set via SetDepsScheduler before Start(). Nil is safe: worker hooks
	// check for nil before notifying.
	depsScheduler *DepsScheduler

	// depBookStore provides GetBookByID and BookFiles for dep evaluation.
	// Set via SetDepBookStore before Start(). Nil is safe: combinedDepStore()
	// falls back to OpsV2DepAdapter (conservative: field_set always unmet).
	depBookStore DepBookStore

	// runContextDecorator optionally decorates each run's context before the
	// op's Run func is invoked (e.g. to stamp SLOG operation-id correlation).
	// Set via SetRunContextDecorator before Start(). Nil is safe: the worker
	// skips decoration and runs with the plain per-run context.
	//
	// This indirection exists so this package never imports the internal
	// logging package directly — that import would leak into
	// pkg/plugin/sdk's dependency tree via this package
	// (SDKGUARD-VIOLATION #1795). Production wiring happens
	// post-construction in internal/server/registry_wire.go.
	runContextDecorator func(ctx context.Context, opID string) context.Context

	// batch manages the M3 per-op-type debounce buckets for Batchable ops.
	batch *batchManager

	// cancelFn cancels the internal goroutine context created in Start().
	// Shutdown() calls this after draining running ops to stop the
	// dispatcher, watchdog, and idle workers before returning.
	cancelFn    context.CancelFunc
	goroutineWG sync.WaitGroup // tracks dispatcher + watchdog + workers + dep-notify goroutines

	// liveReporters are the run reporters whose flush loop may still write to
	// the store. executeRun adds each one and removes it once joined; Shutdown
	// joins the rest. Guarded by reportersMu.
	reportersMu   sync.Mutex
	liveReporters map[*dbReporter]struct{}

	// notifyStopped is set (under mu) in Shutdown just before goroutineWG.Wait()
	// so no new dep-notify goroutine can Add to the WaitGroup after the Wait has
	// begun. releaseRunHandle removes an op from r.running BEFORE the worker
	// calls notifyDepCompletion, so Shutdown's drain loop can reach Wait() in the
	// gap before a notify goroutine enrolls — gating the Add under mu against
	// this flag closes that "Add after Wait" window. Reset in Start() for restart.
	notifyStopped bool

	// Tunable intervals for testing. Zero means use defaults.
	watchdogInterval time.Duration
	// abandonGrace is how long a ctx-canceled op goroutine has to return before
	// it is classified as abandoned. Zero means use defaultAbandonGrace.
	abandonGrace time.Duration
	// sweepInterval controls how often DepsScheduler.SweepTick fires.
	// Zero means use the default (5m).
	sweepInterval time.Duration
	// scanStandDownLease overrides the scan stand-down lease TTL. Zero means use
	// defaultScanStandDownLease. Set via Options; tunable for tests.
	scanStandDownLease time.Duration
	// scanStandDownNow is the clock for stand-down lease expiry. Nil means
	// time.Now; tests inject a fake so lease tests do not depend on how
	// quickly a loaded CI runner wakes from a sleep.
	scanStandDownNow func() time.Time
	// livenessNow is the clock behind the stuck-op watchdog: the attempt
	// start baseline, every liveness/progress stamp, and the watchdog's own
	// "now". Nil means time.Now. All three must read the same clock or the
	// idle time the watchdog computes is meaningless.
	livenessNow func() time.Time
	// runnerHooksForTest is Options.RunnerHooksForTest: nil in production.
	runnerHooksForTest func(opID string) *RunnerHooks
	// scanStandDownGrace is the static re-queue grace from Options (see
	// scanStandDownGraceFor). scanStandDownGraceFn, when set, overrides it
	// with a live value (the server wires the config setting through it).
	scanStandDownGrace   time.Duration
	scanStandDownGraceFn atomic.Pointer[func() time.Duration]

	// watchdogStrikeHook is called on the watchdog goroutine right after a
	// stuck or never_reported strike is written (see SetWatchdogStrikeHook).
	// Atomic because the server installs it after construction.
	watchdogStrikeHook atomic.Pointer[func(kind string)]

	// resumeParamsGuard is asked, with a run's canonical def id and stored
	// params, before an automatic resume re-queues it (resume_guard.go).
	resumeParamsGuard atomic.Pointer[ResumeParamsGuard]

	// sweepStopped is closed by the DepsScheduler sweep-ticker goroutine when
	// it exits. Shutdown joins on it UNCONDITIONALLY (after canceling the
	// internal context) so an in-flight SweepTick — which reads the store via
	// ListWaitingDepsOps — is guaranteed to finish before Shutdown returns and
	// the caller closes the store. Without this, the generic goroutineWG.Wait()
	// abandons the tick goroutine after its 2s escape, letting the caller close
	// the store while a sweep is mid-iteration (panic "pebble: closed",
	// PEBBLE-CLOSED-SWEEPTICK-RESIDUAL). nil when no scheduler was wired at
	// Start (no ticker goroutine spawned). Set fresh in each Start().
	sweepStopped chan struct{}

	// scanGate coordinates maintenance ops standing the library scanner down
	// (see scan_standdown.go). A maintenance op that writes to files under the
	// library root acquires the gate, which cooperatively quiesces any running
	// library.scan and blocks new ones from dispatching until the op releases.
	scanGate scanStandDown

	// scanStandDownStore optionally persists the scan stand-down marker so a
	// reboot while an op holds the gate is visible to the boot resume sweep and
	// the interrupted scan is NOT auto-resumed over the op's half-applied work.
	// Set via SetScanStandDownStore before Start(), mirroring depBookStore's
	// optional post-construction wiring. Nil is safe but NOT reboot-safe: the
	// marker is then in-memory only (correct for tests; production MUST wire it).
	scanStandDownStore standDownPersister
}

// Options contains optional tunable parameters for a Registry. Zero values
// use sensible defaults. Primarily used in tests to shorten intervals.
type Options struct {
	// OpsMetrics overrides the recorder for the OTel run metrics. Nil = the
	// recorder on the global meter provider (opsmetrics.Default). Tests pass
	// one built on a private provider.
	OpsMetrics *opsmetrics.Recorder
	// WatchdogInterval overrides the 30-second watchdog ticker. Zero = default.
	WatchdogInterval time.Duration
	// AbandonedCap overrides the per-plugin abandoned goroutine cap (default 4).
	AbandonedCap int
	// AbandonGrace overrides how long a ctx-canceled op goroutine has to return
	// before it is classified as abandoned (default 5s). Zero = default.
	// Primarily used in tests to make shutdown-drain behavior fast.
	AbandonGrace time.Duration
	// Bus is the SSE event bus (UOS-06). Nil is safe.
	Bus Bus
	// SweepInterval overrides how often DepsScheduler.SweepTick is called.
	// Zero = default (5m). Only meaningful when a DepsScheduler is wired.
	SweepInterval time.Duration
	// ScanStandDownLease overrides the scan stand-down lease TTL (default 5m).
	// Zero = default. Primarily used in tests to observe lease expiry quickly.
	ScanStandDownLease time.Duration
	// ScanStandDownGrace delays re-queuing the quiesced library.scan after the
	// last stand-down holder releases, so a burst of applies does not restart
	// the scan between each one. Zero (the default here) re-queues at once;
	// production sets it through SetScanStandDownGraceFunc from config.
	ScanStandDownGrace time.Duration
	// ScanStandDownNow overrides the clock used for stand-down lease expiry.
	// Nil = time.Now. Tests only.
	ScanStandDownNow func() time.Time
	// LivenessNow overrides the clock the stuck-op watchdog measures idle
	// time with (attempt start, TouchLiveness/UpdateProgress stamps, and the
	// watchdog cycle's now). Nil = time.Now. Tests only: it lets a watchdog
	// test advance time explicitly instead of racing real sleeps against
	// ProgressTimeout on a loaded runner.
	LivenessNow func() time.Time
	// OnWatchdogStrike is called with the strike kind ("stuck" or
	// "never_reported") right after the watchdog writes one of those strikes.
	// Nil = no hook. Same contract as SetWatchdogStrikeHook, which production
	// uses because the container builds the registry without Options.
	OnWatchdogStrike func(kind string)

	// BatchAfterFunc replaces time.AfterFunc as the arming primitive for the
	// Batchable debounce timers: it runs f once after d and returns a function
	// that cancels it, reporting whether it did so before f started. Nil =
	// time.AfterFunc. Tests only: it lets a batching test fire the window
	// explicitly instead of racing a real BatchWindow against goroutine
	// scheduling on a loaded runner.
	BatchAfterFunc func(d time.Duration, f func()) (stop func() bool)

	// RunnerHooksForTest returns the test hooks of one v3 run (RunnerHooks),
	// asked once per attempt by op id; nil, and every production registry,
	// runs with none. Nothing sets it since pkg/ops/opstest was deleted.
	RunnerHooksForTest func(opID string) *RunnerHooks
}

// livenessClock is the watchdog's clock (see Options.LivenessNow).
func (r *Registry) livenessClock() time.Time {
	if r.livenessNow != nil {
		return r.livenessNow()
	}
	return time.Now()
}

// getRunV3 reads a run's v3 record. A registry whose store has no v3 run
// state (runs == nil) answers (nil, nil): no record, which every caller
// already treats as "do it the v2 way".
func (r *Registry) getRunV3(id string) (*database.RunRecord, error) {
	if r.runs == nil {
		return nil, nil
	}
	return r.runs.GetRunV3(id)
}

// transitionRunV3 applies a v3 transition. Callers reach it only with a
// record getRunV3 returned, so runs is set; the nil check keeps a future
// caller from panicking and reports the run as not found instead.
func (r *Registry) transitionRunV3(req database.TransitionRequest) (*database.RunRecord, error) {
	if r.runs == nil {
		return nil, database.ErrRunNotFoundV3
	}
	return r.runs.TransitionRunV3(req)
}

// SetScanStandDownGraceFunc installs a live source for the scan stand-down
// re-queue grace (see releaseScanStandDown), read at each last release. It
// overrides Options.ScanStandDownGrace. Safe to call at any time.
func (r *Registry) SetScanStandDownGraceFunc(fn func() time.Duration) {
	if fn == nil {
		r.scanStandDownGraceFn.Store(nil)
		return
	}
	r.scanStandDownGraceFn.Store(&fn)
}

// SetWatchdogStrikeHook installs fn to be called with the strike kind each
// time the watchdog writes a stuck or never_reported strike (never for
// uncheckpointed, which does not cancel anything). fn runs on the watchdog
// goroutine, the one thing watching a wedged process, so it must return at
// once; a panic in it is recovered and logged. The registry never learns what
// fn does: the server uses it to snapshot the runtime flight recorder. Nil
// removes the hook. Safe to call at any time.
func (r *Registry) SetWatchdogStrikeHook(fn func(kind string)) {
	if fn == nil {
		r.watchdogStrikeHook.Store(nil)
		return
	}
	r.watchdogStrikeHook.Store(&fn)
}

// runStateV3 is everything the registry needs from the ops v3 store
// (05-PR4): read a run's record and move it with a compare-and-set
// transition. It is resolved from the registry's store as a capability
// (database.AsCapability), not demanded by New's signature, because
// database.Store deliberately does not carry the v3 surface
// (TestStoreFlattenedWidth): the production store reaches New through the
// server's search-index decorator, which embeds database.Store and promotes
// only that method set, so the capability lookup walks its Unwrap to the
// *PebbleStore underneath.
type runStateV3 interface {
	GetRunV3(id string) (*database.RunRecord, error)
	TransitionRunV3(req database.TransitionRequest) (*database.RunRecord, error)
}

// The production store must satisfy runStateV3, or the capability lookup in
// NewWithOptions finds nothing even on a bare *PebbleStore and every v3 path
// silently reads "no record". This package already imports database, so the
// assertion sits here, next to the interface it pins, rather than in a test.
var _ runStateV3 = (*database.PebbleStore)(nil)

// HasRunStateV3 reports whether New resolved the ops v3 run state from its
// store (runStateV3). It is false for a store without the v3 surface (a
// mockery mock, or a decorator that neither carries it nor unwraps), in
// which case every v3 path acts as if no run has a v3 record.
// server.NewServer refuses to start a Pebble-backed server whose registry
// reports false here.
func (r *Registry) HasRunStateV3() bool { return r != nil && r.runs != nil }

// New creates a new Registry. workers controls the in-process worker pool size.
// store must implement database.OpsV2Store; the database.Store composite
// interface satisfies this automatically. The v3 run state is resolved from
// the same store (see runStateV3). bus may be nil; it will be wired to the
// real EventHub in UOS-06.
func New(store database.OpsV2Store, logger *slog.Logger, workers int, bus Bus) *Registry {
	return NewWithOptions(store, logger, workers, Options{Bus: bus})
}

// NewWithOptions is like New but accepts optional tunable parameters.
func NewWithOptions(store database.OpsV2Store, lg *slog.Logger, workers int, opts Options) *Registry {
	if workers <= 0 {
		workers = 8
	}
	if lg == nil {
		// logger.FromContext falls back to the process default logger, so a
		// nil here neither panics below nor leaves r.logger nil.
		lg = logger.FromContext(context.Background())
	}
	runs, ok := database.AsCapability[runStateV3](store)
	if !ok {
		// The v3 paths then act as if no run has a v3 record, which is the
		// pre-05-PR4 behavior. When no *PebbleStore is reachable either, this
		// is a test double (or an opaque decorator, which hides the Pebble
		// store too), where the absence is expected and only worth Debug.
		// The Warn branch is reachable only if *PebbleStore stops satisfying
		// runStateV3, which the assertion above rules out at compile time;
		// it stays so that regression is loud should the assertion go. The
		// production signal is server.NewServer, which refuses to start a
		// Pebble-backed server whose registry did not resolve the run state
		// (HasRunStateV3), opaque decorator included.
		msg := "registry: store has no ops v3 run state; stopping runs, the boot sweep and requeue successors are recorded the v2 way only"
		storeType := fmt.Sprintf("%T", store)
		if database.AsPebbleStore(store) != nil {
			lg.Warn(msg, "store_type", storeType)
		} else {
			lg.Debug(msg, "store_type", storeType)
		}
	}
	ops := opts.OpsMetrics
	if ops == nil {
		ops = opsmetrics.Default()
	}
	r := &Registry{
		ops:                ops,
		defs:               make(map[string]OperationDef),
		running:            make(map[string]*runHandle),
		pluginRunning:      make(map[string]int),
		pluginMax:          make(map[string]int),
		concurrencyKeys:    make(map[string]string),
		writeSetDeferred:   make(map[string]string),
		nextRun:            make(chan *queuedRun, workers*2),
		dispatch:           make(chan struct{}, 1),
		store:              store,
		runs:               runs,
		bus:                opts.Bus,
		logger:             lg,
		workers:            workers,
		abandoned:          newAbandonedTracker(opts.AbandonedCap),
		watchdogInterval:   opts.WatchdogInterval,
		abandonGrace:       opts.AbandonGrace,
		sweepInterval:      opts.SweepInterval,
		batch:              newBatchManager(opts.BatchAfterFunc),
		scanGate:           scanStandDown{holders: make(map[string]time.Time)},
		scanStandDownLease: opts.ScanStandDownLease,
		scanStandDownNow:   opts.ScanStandDownNow,
		livenessNow:        opts.LivenessNow,
		runnerHooksForTest: opts.RunnerHooksForTest,
		scanStandDownGrace: opts.ScanStandDownGrace,
	}
	r.SetWatchdogStrikeHook(opts.OnWatchdogStrike)
	return r
}

// SetScanStandDownStore wires the persistent store used to record the scan
// stand-down marker (see scan_standdown.go). Must be called BEFORE Start(),
// mirroring SetDepBookStore. When nil (default), the marker is in-memory only:
// correct for tests, but a reboot while an op holds the gate would then let the
// boot resume sweep restart the scan over the op's half-applied work. Production
// wiring in register.go type-asserts the concrete store to standDownPersister.
func (r *Registry) SetScanStandDownStore(s standDownPersister) {
	r.mu.Lock()
	r.scanStandDownStore = s
	r.mu.Unlock()
	// The operator pause marker rides the same persister rather than adding a
	// second wiring call. Two setters would mean two chances to forget one, and
	// a pause whose marker is not persisted silently resumes at the next
	// deploy — which is exactly the failure the persistence exists to prevent.
	// Wire the operator-pause persister onto the same store. This setter does
	// NOT read it: the marker is restored in Start(), because a setter that
	// performs a database read as a side effect surprises every caller that
	// only wanted to wire a dependency — every test constructing a server with
	// a strict mock store started failing on an unexpected GetSetting, which is
	// the design telling on itself.
	SetPauseStore(s)
}

// SetDepsScheduler wires the dependency scheduler. Must be called BEFORE
// Start(). The scheduler's OnOpCompleted and OnOpFailed are notified
// asynchronously by the worker on status transitions.
func (r *Registry) SetDepsScheduler(s *DepsScheduler) {
	r.mu.Lock()
	r.depsScheduler = s
	r.mu.Unlock()
}

// DepBookStore is the narrow interface the dep evaluator needs to load a book
// and enumerate its files. It is satisfied by *database.PebbleStore in
// production (via a thin shim that maps GetBookFiles→BookFiles) and by any
// fake in tests.
//
// Separation from database.Store is intentional: keeping this interface small
// prevents the registry package from pulling in the full 50-method Store.
type DepBookStore interface {
	GetBookByID(id string) (*database.Book, error)
	// BookFiles returns the file IDs belonging to bookID.
	// May return nil, nil when file enumeration is not available;
	// the evaluator treats an empty list as "unmet" for AllFiles requirements.
	BookFiles(bookID string) ([]string, error)
}

// SetDepBookStore wires the book source used by the dep evaluator for
// ReqFieldSet and AllFiles checks. Must be called BEFORE Start().
// When nil (default), the evaluator falls back to the conservative
// OpsV2DepAdapter (GetBookByID always returns nil → field unmet).
func (r *Registry) SetDepBookStore(bs DepBookStore) {
	r.mu.Lock()
	r.depBookStore = bs
	r.mu.Unlock()
}

// SetRunContextDecorator wires a function that decorates each run's context
// immediately before Run is invoked (e.g. logger.WithOperation, which stamps
// a context-bound *slog.Logger tagged with the operation id for SLOG
// correlation). Must be called BEFORE Start(), mirroring SetDepBookStore:
// the worker reads r.runContextDecorator without locking (see
// combinedDepStore's identical precedent), so it is only safe to set once
// at startup. Nil is safe and simply disables decoration — runs then
// execute with the plain per-run context.
//
// This setter exists so the registry package never has to import the
// internal logging package (or any other decorator source) directly:
// importing it here would leak into pkg/plugin/sdk's allowed-dependency
// tree, since the SDK's public surface is built on type aliases into this
// package (SDKGUARD-VIOLATION #1795). Callers wire the concrete decorator
// post-construction — see internal/server/registry_wire.go.
func (r *Registry) SetRunContextDecorator(fn func(ctx context.Context, opID string) context.Context) {
	r.mu.Lock()
	r.runContextDecorator = fn
	r.mu.Unlock()
}

// combinedDepStore returns a DepStore that delegates OpsV2 methods to r.store
// and book-lookup methods to r.depBookStore. When depBookStore is nil it
// returns OpsV2DepAdapter{r.store}, preserving the original conservative
// behaviour (all field_set requirements unmet).
//
// Called from batchFire and EnqueueOp — both run under r.mu, but since we
// only need a snapshot of the pointer, we access it without locking here.
// Setting depBookStore is safe because it happens once at startup before
// Start() is called.
func (r *Registry) combinedDepStore() DepStore {
	if r.depBookStore == nil {
		return OpsV2DepAdapter{r.store}
	}
	return &combinedDepStoreImpl{ops: r.store, books: r.depBookStore}
}

// combinedDepStoreImpl implements DepStore by delegating OpsV2 calls to ops
// and book lookups to books.
type combinedDepStoreImpl struct {
	ops   database.OpsV2Store
	books DepBookStore
}

func (c *combinedDepStoreImpl) GetDepRev(sub database.OpSubject) (uint64, error) {
	return c.ops.GetDepRev(sub)
}
func (c *combinedDepStoreImpl) GetOpCompletion(sub database.OpSubject, opType string) (uint64, bool, error) {
	return c.ops.GetOpCompletion(sub, opType)
}
func (c *combinedDepStoreImpl) ListFileCompletions(sub database.OpSubject, opType string) (map[string]uint64, error) {
	return c.ops.ListFileCompletions(sub, opType)
}
func (c *combinedDepStoreImpl) BookFiles(bookID string) ([]string, error) {
	return c.books.BookFiles(bookID)
}
func (c *combinedDepStoreImpl) GetBookByID(id string) (*database.Book, error) {
	return c.books.GetBookByID(id)
}

// notifyDepCompletion notifies the scheduler (if wired) that opID completed for
// the given subject asynchronously so the worker is never blocked.
func (r *Registry) notifyDepCompletion(sub Subject, opType string) {
	// Enroll the goroutine in goroutineWG under mu so Shutdown drains it before
	// the caller closes the store (avoids a "pebble: closed" panic). The mu-gated
	// notifyStopped check prevents Add-after-Wait once Shutdown has begun waiting.
	r.mu.Lock()
	sched := r.depsScheduler
	if sched == nil || r.notifyStopped {
		r.mu.Unlock()
		return
	}
	r.goroutineWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.goroutineWG.Done()
		if err := sched.OnOpCompleted(context.Background(), sub, opType); err != nil {
			r.logger.Warn("deps_scheduler: OnOpCompleted error", "op_type", opType, "error", err)
		}
	}()
}

// notifyDepFailed notifies the scheduler (if wired) that opID failed for the
// given subject asynchronously so the worker is never blocked.
func (r *Registry) notifyDepFailed(sub Subject, opType string) {
	// See notifyDepCompletion for why enrollment is gated under mu.
	r.mu.Lock()
	sched := r.depsScheduler
	if sched == nil || r.notifyStopped {
		r.mu.Unlock()
		return
	}
	r.goroutineWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.goroutineWG.Done()
		if err := sched.OnOpFailed(context.Background(), sub, opType); err != nil {
			r.logger.Warn("deps_scheduler: OnOpFailed error", "op_type", opType, "error", err)
		}
	}()
}

// SetBus wires an EventHub to the registry so that operation lifecycle
// events (op.created, op.updated, op.log, op.terminal) are published
// as SSE events. Must be called BEFORE Start(). Safe to call with nil.
func (r *Registry) SetBus(bus Bus) {
	r.mu.Lock()
	r.bus = bus
	r.mu.Unlock()
}

// SetActivityRecorder mirrors operation log lines into the unified Activity
// Log. Safe to call with nil.
//
// The recorder is wrapped in an activityMirror so that an operation's Log call
// never waits on the Activity Log's storage — see activity_mirror.go for the
// 2026-09-11 scan that froze, and was killed, doing exactly that. Replacing or
// clearing the recorder stops the previous mirror's drain goroutine.
func (r *Registry) SetActivityRecorder(recorder ActivityRecorder) {
	var next *activityMirror
	if recorder != nil {
		next = newActivityMirror(recorder, r.logger, activityMirrorQueueSize)
	}
	r.mu.Lock()
	prev := r.activityMirror
	r.activityMirror = next
	if next != nil {
		r.activityRecorder = next
	} else {
		// Untyped nil: a typed-nil *activityMirror would defeat the nil
		// checks in recordActivity.
		r.activityRecorder = nil
	}
	r.mu.Unlock()
	if prev != nil {
		prev.Stop()
	}
}

// SetPluginMaxConcurrent configures the per-plugin concurrency cap.
// A value of 0 (the default) means unlimited.
func (r *Registry) SetPluginMaxConcurrent(plugin string, max int) {
	r.mu.Lock()
	r.pluginMax[plugin] = max
	r.mu.Unlock()
}

// Start launches the dispatcher and worker goroutines. Call once at startup.
// resumeAfterStartup is called first (synchronously in a goroutine context)
// to re-queue or drop ops that were in-flight at the last shutdown.
func (r *Registry) Start(ctx context.Context) {
	if r.onCore.Load() != nil {
		r.logger.Info("registry: runs are core's (tasks flip); HEAD's dispatcher is not started")
		return
	}
	r.logger.Info("registry: starting", "workers", r.workers)
	trackLiveRegistry(r)
	r.registerOpsGauges()
	// Clear the notify gate in case this Registry is being restarted after a
	// prior Shutdown (Shutdown sets notifyStopped to reject late enrollments).
	r.mu.Lock()
	r.notifyStopped = false
	r.mu.Unlock()
	// Restore an operator pause BEFORE resume/dispatch, so a held system does
	// not process a single item between boot and the marker being read.
	r.mu.RLock()
	pauseStore := r.scanStandDownStore
	r.mu.RUnlock()
	if restored, err := RestorePauseState(pauseStore); err != nil {
		r.logger.Warn("could not read the operations pause marker; starting unpaused", "err", err)
	} else if restored {
		st := OperationsPauseState()
		r.logger.Warn("OPERATIONS ARE PAUSED — item dispatch is held until a resume",
			"reason", st.Reason, "by", st.By, "since", st.Since)
	}
	// Write every def registered so far to op_definitions_v2 (RegisterOp
	// writes the later ones), before resume reads the store.
	r.persistRegisteredDefs()
	// Resume must complete before the dispatcher starts accepting new work.
	r.resumeAfterStartup(ctx)
	// Reload any journaled batch buckets from the previous run and re-arm their
	// debounce timers. Must happen after resumeAfterStartup (so defs are registered)
	// and before goroutines start, so the context is already set.
	r.batchReloadOnStart(ctx)

	// Load the dependency scheduler's waiting_deps index now (kept out of
	// NewDepsScheduler so constructing the registry never touches the store).
	// Runs before any goroutine below, so no lock is needed on the index.
	r.mu.RLock()
	startSched := r.depsScheduler
	r.mu.RUnlock()
	if startSched != nil {
		startSched.rebuildIndex()
	}

	// Owned context: Shutdown() cancels this after draining running ops so
	// DB-touching goroutines stop before the caller closes the store.
	internalCtx, cancel := context.WithCancel(ctx)
	r.cancelFn = cancel

	r.goroutineWG.Go(func() { r.runDispatcher(internalCtx) })
	r.goroutineWG.Go(func() { r.runWatchdog(internalCtx) })
	for slot := range r.workers {
		r.goroutineWG.Go(func() { r.startWorker(internalCtx, slot) })
	}

	// Wire the dependency-scheduler sweep ticker if a scheduler has been set.
	// The goroutine is enrolled in goroutineWG so Shutdown() drains it cleanly.
	r.mu.RLock()
	sched := r.depsScheduler
	r.mu.RUnlock()
	r.sweepStopped = nil
	if sched != nil {
		sweepInterval := r.sweepInterval
		if sweepInterval <= 0 {
			sweepInterval = 5 * time.Minute
		}
		sweepStopped := make(chan struct{})
		r.sweepStopped = sweepStopped
		r.goroutineWG.Go(func() {
			// Signal Shutdown that the ticker goroutine has fully exited so it
			// can safely let the caller close the store. See sweepStopped.
			defer close(sweepStopped)
			ticker := time.NewTicker(sweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-internalCtx.Done():
					return
				case <-ticker.C:
					// Skip (and exit) if shutdown has begun: a SweepTick started
					// after the internal context is canceled reads the store via
					// ListWaitingDepsOps and could touch it after the caller
					// closes it (PEBBLE-CLOSED-SWEEPTICK-RESIDUAL). This closes
					// the "next-tick" window; the explicit join in Shutdown
					// closes the "in-flight tick" window.
					if internalCtx.Err() != nil {
						return
					}
					r.mu.RLock()
					activeSched := r.depsScheduler
					r.mu.RUnlock()
					if activeSched != nil {
						activeSched.SweepTick(internalCtx)
					}
				}
			}
		})
	}
}

// ValidateOpDef checks every rule an OperationDef must satisfy on its own, with
// no reference to registry state. RegisterOp calls it first, so this function IS
// the boot contract: whatever it rejects here, the server refuses to start on.
//
// It is exported so a plugin's own tests can assert its def table without standing
// up a Registry (which needs a store). That matters more than it looks. Until
// 2026-08-20 internal/plugins/maintenance guarded its defs by hand-copying a
// SUBSET of these rules into a fake registry; the copy checked ResumePolicy and
// stopped there, so when missing-file-repoint shipped with no Liveness the package
// suite stayed green and the failure surfaced as the SERVER REFUSING TO BOOT --
// twice, in the binary smoke test and again in E2E. A test that reimplements a
// contract can only catch the clauses its author already thought of. Call this
// instead, and a rule added below is enforced everywhere for free.
//
// Rules that depend on what is already registered -- duplicate IDs, requirement
// cycles -- stay in RegisterOp; a def alone cannot answer them.
func ValidateOpDef(def OperationDef) error {
	if def.ID == "" {
		return errors.New("registry: OperationDef.ID must not be empty")
	}
	if strings.Contains(def.ID, ":") {
		return fmt.Errorf("registry: OperationDef.ID must not contain ':' (reserved by completion keyspace): %q", def.ID)
	}
	if def.Run == nil {
		return fmt.Errorf("registry: OperationDef.Run must not be nil (id=%s)", def.ID)
	}
	if def.ResumePolicy == ResumeUnspecified {
		return fmt.Errorf("registry: OperationDef.ResumePolicy must not be ResumeUnspecified (id=%s)", def.ID)
	}
	// Liveness is a required declaration, not a hint. Until 2026-08-16 "report
	// your progress" was a convention that nothing checked, so an op that never
	// touched its reporter was indistinguishable from one that reported and
	// then wedged -- both got a "stuck" strike at five minutes, and the usual
	// response was to raise ProgressTimeout, which hides the first case
	// permanently. Refusing the zero value is what makes the contract a
	// contract.
	if def.Liveness == LivenessUnspecified {
		return fmt.Errorf("registry: OperationDef.Liveness must be declared (id=%s): "+
			"use LivenessRunItems if the op runs its work through registry.RunItems (preferred), "+
			"LivenessManual if it calls reporter.UpdateProgress itself, or LivenessNone with an "+
			"explicit ProgressTimeout if it genuinely cannot report", def.ID)
	}
	// LivenessNone must cost something, or it becomes the default answer.
	// Naming a timeout forces the author to decide how long silence is
	// acceptable for this specific op instead of inheriting 5m by omission.
	if def.Liveness == LivenessNone && def.ProgressTimeout == 0 {
		return fmt.Errorf("registry: OperationDef.Liveness is LivenessNone but ProgressTimeout is unset (id=%s): "+
			"an op that never reports must state how long it may run in silence", def.ID)
	}
	if err := validatePreview(def); err != nil {
		return err
	}
	if err := validateStartPrecondition(def); err != nil {
		return err
	}
	return validateFormerIDs(def)
}

// validatePreview refuses a Preview declaration that does not check, and one
// on a def whose enqueue path does not keep its params as resolved: a
// Batchable def drops them (the batch flush runs with the bucket's subject,
// not the request's params) and MergeQueuedParams merges them into an already
// queued run, so the mode a start request resolved is not the mode that runs.
func validatePreview(def OperationDef) error {
	if def.Preview.IsZero() {
		return nil
	}
	if err := def.Preview.Check(); err != nil {
		return fmt.Errorf("registry: OperationDef.Preview (id=%s): %w", def.ID, err)
	}
	if def.Batchable {
		return fmt.Errorf("registry: OperationDef.Preview (id=%s) is declared on a Batchable def, whose enqueue drops the resolved params", def.ID)
	}
	if def.MergeQueuedParams != nil {
		return fmt.Errorf("registry: OperationDef.Preview (id=%s) is declared on a def with MergeQueuedParams, which can merge a preview into a queued live run", def.ID)
	}
	return nil
}

// RegisterOp validates and registers an OperationDef.
//
// The stateless rules live in ValidateOpDef and are deliberately NOT re-listed
// here: this comment used to enumerate five of them and silently omitted both
// Liveness checks after they were added, which is exactly how a stale doc comment
// becomes a wrong one. Read ValidateOpDef for the current list.
//
// On top of those, RegisterOp rejects a def whose ID is already registered, or
// whose Requires graph would introduce a cycle.
func (r *Registry) RegisterOp(def OperationDef) error {
	if err := ValidateOpDef(def); err != nil {
		return err
	}

	r.mu.Lock()
	if _, exists := r.defs[def.ID]; exists {
		r.mu.Unlock()
		return fmt.Errorf("registry: OperationDef already registered (id=%s)", def.ID)
	}
	if err := r.checkAliasCollisionsLocked(def); err != nil {
		r.mu.Unlock()
		return err
	}

	// Cycle check: build the full requirement graph including the new def and
	// verify there are no cycles. Rejects the registration if a cycle is found.
	// This runs under the write lock so the graph view is consistent.
	if len(def.Requires) > 0 {
		graph := make(map[string][]Requirement, len(r.defs)+1)
		for id, d := range r.defs {
			graph[id] = d.Requires
		}
		graph[def.ID] = def.Requires
		if err := CheckRequirementCycle(graph); err != nil {
			r.mu.Unlock()
			return fmt.Errorf("registry: RegisterOp(%s): %w", def.ID, err)
		}
	}

	// The ONLY write to r.defs in this package -- every other reference is a
	// read. That is what makes the validation above a contract rather than a
	// suggestion: there is no second path by which a def reaches the registry,
	// so no op can exist without having declared its Liveness and ResumePolicy.
	// If you are about to add another assignment here, route it through this
	// function instead.
	r.defs[def.ID] = def
	r.publishAliasesLocked(def)
	persist := r.defsPersisted
	r.mu.Unlock()
	// def_id is a closed label set (spec 11 rule C1): only registered defs
	// get their own series, anything else folds into "other".
	opsmetrics.RegisterDefID(def.ID)

	// Persist to op_definitions_v2 once the registry has started (Start
	// writes every def registered before it). Best-effort; log on error.
	if persist {
		if err := r.upsertDefToDB(def); err != nil {
			r.logger.Warn("registry: failed to upsert op_definitions_v2", "id", def.ID, "error", err)
		}
	}

	// Log the opted-out set at WARN on every boot. An op that never reports is
	// a permanent blind spot for the watchdog; keeping the list visible in the
	// startup log is what stops it from growing quietly.
	if def.Liveness == LivenessNone {
		r.logger.Warn("registry: registered op that never reports progress",
			"id", def.ID, "plugin", def.Plugin, "progress_timeout", def.ProgressTimeout,
			"hint", "the watchdog cannot tell whether this op is working or wedged")
	}

	r.logger.Info("registry: registered op", "id", def.ID, "plugin", def.Plugin,
		"liveness", def.Liveness.String())
	return nil
}

// persistRegisteredDefs writes every registered def to op_definitions_v2 and
// marks the registry so RegisterOp writes later ones itself. The snapshot and
// the mark are taken under one lock, so a def registered concurrently is
// written exactly by one side. Best-effort per def, as RegisterOp's write.
func (r *Registry) persistRegisteredDefs() {
	r.mu.Lock()
	if r.defsPersisted {
		r.mu.Unlock()
		return
	}
	r.defsPersisted = true
	defs := make([]OperationDef, 0, len(r.defs))
	for _, d := range r.defs {
		defs = append(defs, d)
	}
	r.mu.Unlock()
	slices.SortFunc(defs, func(a, b OperationDef) int { return strings.Compare(a.ID, b.ID) })
	for _, def := range defs {
		if err := r.upsertDefToDB(def); err != nil {
			r.logger.Warn("registry: failed to upsert op_definitions_v2", "id", def.ID, "error", err)
		}
	}
}

// upsertDefToDB writes the def to op_definitions_v2.
func (r *Registry) upsertDefToDB(def OperationDef) error {
	capsJSON, _ := json.Marshal(def.Capabilities)
	permsJSON, _ := json.Marshal(def.Permissions)
	triggersJSON, _ := json.Marshal(triggersToNames(def.Triggers))
	dependsJSON, _ := json.Marshal(def.DependsOn)
	phasesJSON, _ := json.Marshal(phaseNames(def.Phases))

	var schedCron *string
	if def.Schedule != nil {
		schedCron = def.Schedule
	}

	timeoutSecs := int(def.Timeout.Seconds())

	return r.store.UpsertOpDefinitionV2(database.OpDefinitionV2Row{
		ID:             def.ID,
		Plugin:         def.Plugin,
		DisplayName:    def.DisplayName,
		Description:    def.Description,
		Capabilities:   string(capsJSON),
		Permissions:    string(permsJSON),
		Cancellable:    def.Cancellable,
		ResumePolicy:   resumePolicyName(def.ResumePolicy),
		ScheduleCron:   schedCron,
		Triggers:       string(triggersJSON),
		DependsOn:      string(dependsJSON),
		Phases:         string(phasesJSON),
		TimeoutSeconds: timeoutSecs,
		RegisteredAt:   time.Now().UTC(),
	})
}

// EnqueueOp creates a new queued run for the given def. Returns the ULID of
// the new run.
//
// Batchable ops: when def.Batchable is true this call does NOT immediately
// create a row. The subject is added to the per-op-type bucket and ("", nil)
// is returned. The op ID is assigned at flush time (timer fire). Callers that
// need the resulting op ID may subscribe to the op.created SSE event. All
// existing callers ignore or log the returned ID, so this is safe.
func (r *Registry) EnqueueOp(ctx context.Context, defID string, params any, opts ...EnqueueOption) (string, error) {
	def, ok := r.lookupDef(defID)
	if !ok {
		// Under the tasks flip step 4b deletes plugins' HEAD defs package by
		// package, so a caller still starting one by HEAD ID (a dedup or
		// acoustid button) reaches core through the forward, which resolves
		// the ID with kindrename and refuses one that names no native kind.
		if fwd := r.onCore.Load(); fwd != nil {
			return r.enqueueOnCore(ctx, *fwd, defID, params, opts)
		}
		return "", fmt.Errorf("registry: unknown defID %q", defID)
	}
	// Past this line only the canonical ID exists: a caller that sent a former
	// ID takes the same admission lock, batch bucket and dedupe key as one that
	// sent the new ID, and the row below is written under the canonical ID.
	r.noteAliasUse(defID, aliasEntryEnqueue)
	defID = def.ID

	// Marshal params. This runs FIRST — above both the batchable branch and the
	// ConcurrencyKey dedupe — because all three need the same bytes: the batch
	// branch to extract a subject, the dedupe to compare this request against
	// the active op's stored params, and the insert below to persist them. Nil
	// params normalize to "{}" HERE, before any comparison, so a nil caller and
	// an empty-struct caller are byte-identical rather than spuriously distinct.
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return "", fmt.Errorf("registry: marshal params: %w", err)
		}
		rawParams = b
	} else {
		rawParams = json.RawMessage("{}")
	}

	// Apply options. Read first: the start precondition below judges the request
	// by them, and the dedupe further down compares the request's actor with the
	// active run's (DedupeSameActorOnly).
	eopts := &EnqueueOptions{}
	for _, opt := range opts {
		opt(eopts)
	}

	// The definition's own start precondition (OperationDef.StartPrecondition).
	// Before the batch and merge branches as well as the insert, so a refused
	// start leaves nothing behind whichever of them it would have taken. Every
	// route that starts an operation arrives here, so a refusal made here is
	// made by all of them.
	if def.StartPrecondition != nil {
		if err := def.StartPrecondition(ctx, *eopts); err != nil {
			return "", err
		}
	}

	// Under the tasks flip core runs the op: forwarded after the precondition,
	// so a start HEAD's definition refuses (the diagnostics export with no
	// account, AUTH-OFF-EXPORT) is refused on core too.
	if fwd := r.onCore.Load(); fwd != nil {
		return r.enqueueOnCore(ctx, *fwd, defID, params, opts)
	}

	// --- M3 Batching: intercept before ConcurrencyKey dedupe ---
	// For Batchable ops we bucket the subject and return early.
	// Per-enqueue WithRequires options cannot be journaled and are therefore
	// ignored for batchable ops (requirements must be on OperationDef.Requires).
	if def.Batchable {
		sub := subjectFromParams(rawParams)
		if sub.ID == "" {
			// No subject derivable — fall through to normal non-batched path so
			// no-subject batchable ops are not silently dropped.
			r.logger.Warn("registry: batchable op has no subject in params; falling through to non-batch enqueue",
				"def_id", logger.SanitizeLogValue(defID))
		} else {
			bw, bmw := effectiveBatchWindows(def)
			r.batchAdd(defID, database.OpSubject{Type: sub.Type, ID: sub.ID}, bw, bmw)
			r.logger.Debug("registry: batchable op bucketed",
				"def_id", logger.SanitizeLogValue(defID), "subject_type", logger.SanitizeLogValue(sub.Type), "subject_id", logger.SanitizeLogValue(sub.ID))
			return "", nil // op ID assigned at flush time
		}
	}

	if def.MergeQueuedParams != nil {
		mergedID, merged, mergeErr := r.tryMergeQueuedParams(def, rawParams)
		if mergeErr != nil {
			return "", mergeErr
		}
		if merged {
			return mergedID, nil
		}
	}

	// Admission: from the dedupe read of the active set below to the insert
	// that adds this run to it, hold the def's admission lock, so a concurrent
	// RetryInterrupted of the same def cannot fall between the two (and vice
	// versa). Released right after the insert, BEFORE op.created is published:
	// a bus subscriber that enqueues must never find this lock held.
	releaseAdmission := sync.OnceFunc(r.admissionLock(defID).Unlock)
	r.admissionLock(defID).Lock()
	defer releaseAdmission()

	// Dedupe: if this defID has a non-empty ConcurrencyKey, and an op for
	// the same defID is already queued or running, return the existing op
	// id rather than enqueueing a duplicate. ConcurrencyKey serializes
	// RUNS but doesn't dedupe QUEUE entries — without this guard, every
	// cron tick piles up another row while the previous run is still in
	// flight (symptom: Active Operations panel shows "Purge Soft-Deleted"
	// twice from one cron schedule + one maintenance.window pass).
	if def.ConcurrencyKey != "" {
		if active, listErr := r.store.ListActiveOperationsV2(); listErr == nil {
			for _, op := range active {
				// A row persisted before a rename carries the former ID.
				if r.canonicalDefID(op.DefID) != defID {
					continue
				}
				// C-3: skip zombie rows — a row can be left "running" with no
				// live run handle (crash windows, historical abandonment bugs).
				// Deduping against such a row returns a dead op's ID for every
				// future enqueue of this def until restart, silently disabling
				// the op type. Only "running" rows are checked: "queued" rows
				// legitimately have no handle until dispatched.
				if op.Status == "running" && !r.hasLiveHandle(op.ID) {
					r.logger.Warn("registry: enqueue dedupe skipping zombie running row (no live handle)",
						"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID))
					continue
				}
				// 05-PR4: a stopping run (its goroutine outlived the abandon
				// grace) keeps reading "running" in v2 until the goroutine
				// returns -- v3 stopping mirrors as running -- and it HAS a
				// live handle, so the skip above does not catch it. Deduping
				// against it would hand every future enqueue of this def the
				// stopped run's id, which is the C-3 trap again: the op type
				// silently disabled until the zombie exits. A new run is
				// queued instead, and Gate 3 holds it until the key frees.
				if op.Status == "running" && r.isZombie(op.ID) {
					r.logger.Info("registry: enqueue dedupe skipping a stopping run (goroutine has not returned)",
						"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID))
					continue
				}
				// A def that runs under its requester's identity must not hand one
				// requester another's run (DedupeSameActorOnly): the run keeps the
				// account and permission set it was first started with, so folding
				// would give the second requester a run capped to the first (or
				// refuse them a run they believe they started). A new run is queued
				// instead and Gate 3 serializes the two.
				if def.DedupeSameActorOnly && !sameActorAndPermissions(op, eopts) {
					r.logger.Info("registry: active op was started by a different actor or permission set — queueing a second run",
						"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID), "status", op.Status)
					continue
				}
				// ConcurrencyKey serializes RUNS (dispatcher Gate 3); it was never
				// meant to drop QUEUE entries carrying different work. Only reuse
				// the active op when this request asks for the SAME thing.
				//
				// Comparison is byte-equality on the marshalled params, NOT
				// semantic equality: differing key order, whitespace, or an
				// omitempty field present as its zero value all compare UNEQUAL
				// and therefore QUEUE a second run. That is deliberate and is the
				// safe direction — a spurious extra queued row is a redundant run
				// that Gate 3 serializes, whereas canonicalizing the JSON would
				// reintroduce a path that silently discards a caller's request.
				//
				// The ONE exception is legacy_op_id, handled in
				// sameParamsIgnoringLegacyID below. See that function for why it
				// does not weaken the rule above.
				sameWork := def.DedupeQueuedRuns ||
					def.Schedule != nil || // cron tick: the pile-up case this dedup was written for
					sameParamsIgnoringLegacyID(rawParams, []byte(op.Params))
				if !sameWork {
					r.logger.Info("registry: active op exists but params differ — queueing a second run",
						"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID), "status", op.Status)
					// `continue`, not `break`: another active row for the same def
					// may still match this request byte-for-byte.
					continue
				}
				// A def that declares a Preview has two kinds of run: one that
				// writes and one that does not. DedupeQueuedRuns and Schedule
				// collapse any request into the active row, so without this a
				// live start while the cron preview was queued got the
				// preview's id back (and a preview start a live run's). Only a
				// row in the same mode may absorb the request; otherwise a new
				// row is queued and Gate 3 serializes the two.
				//
				// Byte-identical params are the same request whatever SameMode
				// can read from them: a body whose mode it cannot read (a
				// non-bool mode value, two case variants of a key whose values
				// differ, dry_run and dryRun that disagree) would otherwise
				// never fold, and every cron tick sending it would queue
				// another row.
				if !def.Preview.IsZero() &&
					!sameParamsIgnoringLegacyID(rawParams, []byte(op.Params)) &&
					!def.Preview.SameMode(rawParams, []byte(op.Params)) {
					r.logger.Info("registry: active op exists in the other mode (preview vs live) — queueing a second run",
						"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID), "status", op.Status)
					continue
				}
				r.logger.Info("registry: enqueue deduped — active op exists",
					"op_id", op.ID, "def_id", logger.SanitizeLogValue(defID), "status", op.Status)
				return op.ID, nil
			}
		}
	}

	// Priority: option overrides def default.
	priority := def.DefaultPriority
	if eopts.Priority != nil {
		priority = *eopts.Priority
	}

	allReqs := def.Requires

	// Dependency check: evaluate requirements; park if any unmet.
	status := "queued"
	var subjectType, subjectID string
	var reqSnapshotRev uint64
	var requirementsJSON string

	if len(allReqs) > 0 {
		// Resolve subject from params (v1: book_id key).
		sub := subjectFromParams(rawParams)
		subjectType = sub.Type
		subjectID = sub.ID

		// Marshal requirements for persistence.
		if b, err := json.Marshal(allReqs); err == nil {
			requirementsJSON = string(b)
		}

		// Evaluate: if subject is empty or requirements unmet, park.
		satisfied := false
		if sub.ID != "" {
			// Snapshot the current dep_rev so wakeup can compare.
			if rev, err := r.store.GetDepRev(database.OpSubject{Type: sub.Type, ID: sub.ID}); err == nil {
				reqSnapshotRev = rev
			}
			ok, _, err := AllSatisfied(r.combinedDepStore(), allReqs, sub)
			if err == nil {
				satisfied = ok
			}
		}
		if !satisfied {
			status = "waiting_deps"
		}
	}

	// Generate ULID.
	opID := ulid.Make().String()

	now := time.Now().UTC()

	var parentID *string
	if eopts.ParentID != "" {
		parentID = &eopts.ParentID
	}
	var actorUserID *string
	if eopts.ActorUserID != "" {
		actorUserID = &eopts.ActorUserID
	}
	var parentSpanID *string
	if eopts.ParentSpanID != "" {
		parentSpanID = &eopts.ParentSpanID
	}
	traceID := eopts.TraceID
	if traceID == "" {
		traceID = ulid.Make().String()
	}
	spanID := eopts.SpanID
	if spanID == "" {
		spanID = ulid.Make().String()
	}

	row := database.OperationV2Row{
		ID:               opID,
		DefID:            def.ID,
		Plugin:           def.Plugin,
		ParentID:         parentID,
		ActorUserID:      actorUserID,
		ActorAuthMethod:  eopts.ActorAuthMethod,
		ActorPermissions: eopts.ActorPermissions,
		OwnerApply:       eopts.OwnerApply,
		TraceID:          traceID,
		SpanID:           spanID,
		ParentSpanID:     parentSpanID,
		Status:           status,
		Priority:         int(priority),
		Params:           string(rawParams),
		QueuedAt:         now,
		SubjectType:      subjectType,
		SubjectID:        subjectID,
		Requirements:     requirementsJSON,
		ReqSnapshotRev:   reqSnapshotRev,
	}

	stampQueuedSummary(def, &row)

	if err := r.store.InsertOperationV2(row); err != nil {
		return "", fmt.Errorf("registry: insert operation_v2: %w", err)
	}
	releaseAdmission()

	if status == "waiting_deps" {
		r.logger.Info("registry: parked op (waiting_deps)", "op_id", opID, "def_id", logger.SanitizeLogValue(defID),
			"subject_type", logger.SanitizeLogValue(subjectType), "subject_id", logger.SanitizeLogValue(subjectID))
	} else {
		r.logger.Info("registry: enqueued op", "op_id", opID, "def_id", logger.SanitizeLogValue(defID), "priority", priority)
	}

	r.publishOpCreated(row, false)

	// Signal the dispatcher only for queued ops (waiting_deps are not dispatchable).
	if status == "queued" {
		r.pingDispatch()
	}

	return opID, nil
}

// subjectFromParams extracts a Subject from a serialized params JSON blob.
// v1 convention: params["book_id"] → Subject{Type:"book", ID:<value>}.
// Returns a zero Subject when params don't contain a recognized subject key.
func subjectFromParams(params json.RawMessage) Subject {
	if len(params) == 0 {
		return Subject{}
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(params, &p); err != nil {
		return Subject{}
	}
	if raw, ok := p["book_id"]; ok {
		var id string
		if err := json.Unmarshal(raw, &id); err == nil && id != "" {
			return Subject{Type: "book", ID: id}
		}
	}
	return Subject{}
}

// subjectsFromParams extracts all subjects from a serialized params JSON blob,
// handling both the v1 single-subject shape and the batched-op shape.
//
//   - v1 (single): params["book_id"] → one Subject{Type:"book", ID:<value>}
//   - batched:     params["subjects"] → []Subject decoded from OpSubject json tags
//
// Returns nil (empty slice) when params contain no recognized subject keys.
func subjectsFromParams(params json.RawMessage) []Subject {
	if len(params) == 0 {
		return nil
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(params, &p); err != nil {
		return nil
	}

	// Batched shape: {"subjects":[{"type":"book","id":"..."},...]}
	if raw, ok := p["subjects"]; ok {
		var dbSubs []database.OpSubject
		if err := json.Unmarshal(raw, &dbSubs); err == nil {
			out := make([]Subject, 0, len(dbSubs))
			for _, s := range dbSubs {
				if s.ID != "" {
					out = append(out, Subject{Type: s.Type, ID: s.ID})
				}
			}
			return out
		}
	}

	// v1 single-subject shape: {"book_id":"..."}
	if raw, ok := p["book_id"]; ok {
		var id string
		if err := json.Unmarshal(raw, &id); err == nil && id != "" {
			return []Subject{{Type: "book", ID: id}}
		}
	}
	return nil
}

// admissionLock returns the per-def mutex described on Registry.admitLocks,
// creating it on first use. Lock order where both are taken: retryMu first,
// then the admission lock.
func (r *Registry) admissionLock(defID string) *sync.Mutex {
	v, _ := r.admitLocks.LoadOrStore(defID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// publishOpCreated fans out an op.created SSE event so the UI's operations
// bell can pick up newly enqueued OR server-resumed ops without waiting for
// the next op.updated event. The "resumed" flag distinguishes startup
// resume from a fresh enqueue so the client can render a "Resumed" badge
// if desired (currently it just triggers loadFromServer()).
func (r *Registry) publishOpCreated(row database.OperationV2Row, resumed bool) {
	if r.bus == nil {
		return
	}
	_ = r.bus.Publish(context.Background(), "op.created", map[string]any{
		"op_id":    row.ID,
		"def_id":   row.DefID,
		"plugin":   row.Plugin,
		"status":   row.Status,
		"priority": row.Priority,
		"resumed":  resumed,
	})
}

// publishOpTerminal fans out an op.terminal SSE event (R-1) whenever an
// operation reaches a terminal status (completed, failed, canceled, timeout,
// interrupted_*, or force-dropped). Without it, the UI's operations bell keeps
// rendering a finished op as "running" until the next manual refresh — the
// backend never told it the op ended. The frontend
// (web/src/stores/useOperationsStore.ts) responds to this event by reloading
// operation state from the server.
//
// context.Background() is used deliberately (not the run's context): every
// terminal call site reaches here AFTER the run context has been canceled
// (canceled/timeout/abandon paths) or is about to be, so passing runCtx would
// make the publish a no-op on exactly the paths that most need it. The bus is
// nil-safe; publishOpTerminal is a no-op when no bus is wired.
//
// This is also the single choke point every terminal-transition call site
// (worker.go's canceled/abandoned/normal paths, deps_scheduler.go,
// and Cancel below) already routes through, so it doubles as the cleanup
// point for the OPS-5 per-op progress gauges (metrics.SetOpProgress): without
// deleting them here, audiobook_organizer_op_items_processed/_total would
// accumulate one label-series per historical op_id forever. This runs
// regardless of whether a bus is wired.
func (r *Registry) publishOpTerminal(opID, defID, status string) {
	metrics.ClearOpProgress(opID, defID)

	// Mirror the terminal status onto the legacy v1 operations row, if this op
	// has one. Done here rather than at the four call sites because every
	// terminal path already funnels through this function, so no future
	// terminal path can forget it — which is exactly how the scheduler's ops
	// ended up permanently "pending" while a handful of hand-written call sites
	// got it right.
	r.propagateLegacyOpStatus(opID, status)

	if r.bus == nil {
		return
	}
	_ = r.bus.Publish(context.Background(), "op.terminal", map[string]any{
		"op_id":  opID,
		"def_id": defID,
		"status": status,
	})
}

// Cancel cancels an operation by id. The ROW decides the outcome; an
// in-process handle only records the user's intent on the way:
//
//   - a running op (full handle) has its write permit revoked, userCanceled
//     set and its context canceled;
//   - an op claimed by the dispatcher but not yet picked up by a worker (a
//     stub handle with nil cancel, sitting in the buffered nextRun channel) is
//     flagged so the worker drops it before Run (C-1: this used to be a silent
//     no-op and the op ran anyway);
//   - a zombie (its goroutine outlived the abandon grace, so its handle stays
//     in r.running until the goroutine exits) was already stopped -- fence
//     revoked, context canceled -- and is v3 "stopping": its row reads
//     "running" until the goroutine returns. cancelStoppingRun records the
//     cancel on its decided final status, and the row is written now only
//     when the cancel changes that outcome (see there).
//
// Then the row is moved to "canceled" with a compare-and-set from the status
// Cancel read, so no concurrent writer's status is ever overwritten: first
// lock-free from "queued", then by cancelByRow under retryMu for every other
// live status (interrupted_quiesced, waiting_deps, interrupted_ask, "running"
// with no live handle), so the startup resume sweep never picks the row up
// again. See cancelByRow for why the handle alone cannot decide.
//
// Returns ErrOpNotFound for an unknown id or a row that is already terminal,
// except when this call stopped a live run, flagged a stub whose row then
// reads canceled, or found a zombie: those return nil (the run finished, or is
// still stopping, while it was being canceled). A store error after this call
// stopped a live run is logged and answered with nil (cancelStoreError).
func (r *Registry) Cancel(opID string) error {
	h, running := r.handleForCancel(opID)

	// A zombie skips ONLY the handle work below and goes on to the row. Its
	// context is already canceled and its fence revoked, so there is nothing
	// to stop. Its row reads "running" (v3 stopping) until its goroutine
	// returns, and the status written then was decided at abandonment: for a
	// scan stand-down quiesce that is interrupted_quiesced, a live,
	// resumable status. cancelByRow hands such a row to cancelStoppingRun,
	// which makes the cancel win over that outcome. Returning early here (as
	// 05-PR3 first did) answered success and left the quiesce outcome in
	// place, so the scan the user had just canceled ran again.
	zombie := running && h.cancel != nil && h.zombie.Load()
	if zombie {
		r.logger.Info("registry: cancel of an op already stopping (goroutine has not exited yet); canceling its row",
			"op_id", logger.SanitizeLogValue(opID))
	}
	in := cancelIntent{
		zombie:      zombie,
		flaggedStub: running && h.cancel == nil,
	}
	if running && !zombie && h.cancel != nil {
		r.cancelLiveHandle(opID, h)
		in.live = h
		// Read AFTER userCanceled is set: a run that claims its row after
		// this read starts with that flag and a canceled context, and records
		// "canceled" itself. true means a run that had claimed its row is
		// stopped now. false is conservative, not exact: the worker sets
		// claimed just AFTER its claim's compare-and-set returns, so a run
		// that claimed a moment ago can still read false here. The only cost
		// is that a store error in the follow-up is then returned (a failed
		// cancel) for a run that was in fact stopped and will record
		// "canceled" itself.
		in.stopped = h.claimed.Load()
	}

	// Lock-free first attempt: a queued row, including the row of a flagged
	// stub and of a worker that registered its handle but has not claimed the
	// row yet. The worker's claim (queued->running) and its stand-down pickup
	// gate (queued->interrupted_quiesced) are compare-and-sets from "queued"
	// too, so exactly one of them and this write applies.
	updated, err := r.store.UpdateOperationV2StatusIf(opID, "queued", "canceled", nil, nil, nil)
	if err != nil {
		return r.cancelStoreError(opID, in, err)
	}
	if updated {
		r.logger.Info("registry: canceled queued op", "op_id", logger.SanitizeLogValue(opID),
			"stub_flagged", in.flaggedStub)
		// R-1: a queued op that loses its claim is never run, so no worker-path
		// op.terminal fires -- publish it here or the UI bell leaves the op
		// phantom-"running". A flagged stub is the exception: the worker that
		// drops it publishes its own. def_id is best-effort (the FE only needs
		// op_id); an empty def_id on a lookup miss is harmless.
		if !in.flaggedStub {
			defID := ""
			if row, gerr := r.store.GetOperationV2(opID); gerr == nil && row != nil {
				defID = row.DefID
			}
			r.publishOpTerminal(opID, defID, "canceled")
		}
		return nil
	}
	return r.cancelByRow(opID, in)
}

// cancelIntent is what Cancel did to an in-process handle before it turned to
// the row, which cancelByRow needs to answer a row it finds terminal.
type cancelIntent struct {
	// live is the full handle Cancel canceled (cancelLiveHandle), if any.
	live *runHandle
	// stopped: live had already claimed its row (queued->running), so a run
	// was actually stopped. A full handle is registered BEFORE the claim and
	// before the stand-down pickup gate's write, so finding one does not mean
	// a run was going.
	stopped bool
	// zombie: the handle found was a zombie; its run was already stopped.
	zombie bool
	// flaggedStub: the handle found was a dispatcher stub, now flagged so the
	// worker drops the run and writes "canceled" itself.
	flaggedStub bool
}

// cancelRowAttempts bounds cancelByRow's read-then-compare-and-set loop.
// Under retryMu every transition out of a live status that Cancel can read is
// one-way -- waiting_deps->queued (deps scheduler), queued->running or
// queued->interrupted_quiesced (a worker), anything->terminal -- so a row can
// change under the loop only a few times before it settles.
const cancelRowAttempts = 4

// cancelByRow cancels opID by its persisted row, deciding by the row's
// CURRENT status rather than by which handle is registered. Each attempt reads
// the row and then writes "canceled" only with a compare-and-set from the
// status it read; a miss means another writer moved the row in between, so it
// reads again and decides again.
//
// Why the row and not the handle. A worker registers its full handle (with a
// cancel func) BEFORE either of the two status writes it can make from
// "queued": the claim to "running", or the scan stand-down pickup gate's write
// of interrupted_quiesced. So "a full handle is registered" does not mean "the
// op is running". Answering a lost compare-and-set by canceling the handle,
// as Cancel did, canceled a context nobody waited on when the gate had won:
// the row stayed interrupted_quiesced and the stand-down release resumed the
// scan the user had just canceled.
//
// Why a compare-and-set for every status. The live statuses Cancel can read
// are not stable while it holds retryMu: the deps scheduler promotes
// waiting_deps to queued (PromoteToQueued does not take retryMu) and a worker
// can then claim and start the row. An unconditional "canceled" written after
// that overwrote a live run's status while the run kept going with no
// userCanceled flag, and the run's own terminal write later replaced
// "canceled". The compare-and-set misses instead, the re-read sees "running",
// and the live handle is canceled.
//
// Why retryMu. The runtime re-queue paths -- resumeQuiescedOp (a stand-down
// holder releasing or giving up, possibly while the quiesced scan is still a
// zombie) and RetryInterrupted -- read an interrupted row and then flip it to
// queued with an unconditional write. A cancel landing between that read and
// that flip would be overwritten: the row ends queued and the scan runs.
// Holding retryMu, which both of them hold across their read-then-flip, makes
// the three mutually exclusive: either the re-queue finished first (this read
// sees "queued") or it runs after and sees "canceled", which it skips. The
// boot resume sweep (ListResumableOperationsV2) runs before the HTTP server
// serves, so it cannot interleave. The dispatcher and the workers never take
// retryMu; the compare-and-sets above are what make them safe.
func (r *Registry) cancelByRow(opID string, in cancelIntent) error {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	for range cancelRowAttempts {
		row, gerr := r.store.GetOperationV2(opID)
		if gerr != nil || row == nil || row.ID == "" {
			if in.live != nil {
				if gerr == nil {
					gerr = errors.New("the row is missing")
				}
				return r.cancelStoreError(opID, in, fmt.Errorf("reading the row after canceling its run: %w", gerr))
			}
			return ErrOpNotFound
		}
		if isTerminalStatus(row.Status) {
			switch {
			case in.live != nil, in.zombie:
				// The run this call stopped (or found already stopping)
				// finished meanwhile: a cancel racing completion is not a 404.
				return nil
			case in.flaggedStub && row.Status == "canceled":
				// The worker honored the flag, or a concurrent cancel won.
				return nil
			}
			// Includes a flagged stub whose row the worker's restart-strike
			// check already dropped (interrupted_dropped is written before
			// the worker looks at the flag): nothing runs, but the row is not
			// canceled, so the cancel did not take.
			return ErrOpNotFound
		}
		switch row.Status {
		case "queued":
			updated, err := r.store.UpdateOperationV2StatusIf(opID, "queued", "canceled", nil, nil, nil)
			if err != nil {
				return r.cancelStoreError(opID, in, err)
			}
			if updated {
				r.logger.Info("registry: canceled re-queued op", "op_id", logger.SanitizeLogValue(opID))
				if !in.flaggedStub {
					r.publishOpTerminal(opID, row.DefID, "canceled")
				}
				return nil
			}
			continue
		case "running":
			// A worker claimed the row (its handle is registered before the
			// claim), so a running row with a live handle is that run: stop
			// it. userCanceled is set before this returns, and the worker
			// honors it whenever it decides or writes the final status after
			// that: finalStatusForCanceledRun checks it first, and
			// writeRunTerminalStatus turns an interrupted_* status it has just
			// written into "canceled" when it is set.
			if h, ok := r.handleForCancel(opID); ok && h.cancel != nil {
				if !h.zombie.Load() {
					if h != in.live {
						r.cancelLiveHandle(opID, h)
					}
					return nil
				}
				// A stopping run: settled without a row write unless the
				// cancel changes its decided outcome.
				if r.cancelStoppingRun(opID, h) {
					return nil
				}
			}
			// Nothing live owns the row: either nothing in this process does
			// (a crash left it "running"), the run has finished and released
			// its handle but not yet written its final status (the worker
			// releases first), or it is a zombie whose decided outcome this
			// cancel just changed (cancelStoppingRun). Cancel the row. The
			// worker's final write is a compare-and-set from "running": it
			// keeps this "canceled" when the run was stopped (interrupted_* or
			// canceled), and records a completed or failed run's real outcome
			// over it (writeRunTerminalStatus, keepsUserCancel).
		}
		now := time.Now().UTC()
		msg := fmt.Sprintf("canceled by user while %s (not running)", row.Status)
		if row.Status == "running" {
			msg = "canceled by user while running (no live run in this process)"
		}
		if in.zombie {
			msg = fmt.Sprintf("canceled by user while %s (run already stopped; its goroutine had not exited yet)", row.Status)
		}
		updated, err := r.store.UpdateOperationV2StatusIf(opID, row.Status, "canceled", nil, &now, &msg)
		if err != nil {
			return r.cancelStoreError(opID, in, err)
		}
		if updated {
			r.logger.Info("registry: canceled persisted non-running op",
				"op_id", logger.SanitizeLogValue(opID), "def_id", row.DefID, "previous_status", row.Status)
			r.publishOpTerminal(opID, row.DefID, "canceled")
			return nil
		}
	}
	return r.cancelStoreError(opID, in,
		fmt.Errorf("its status kept changing; gave up after %d attempts", cancelRowAttempts))
}

// cancelStoppingRun records a user cancel on a stopping run: a zombie, whose
// goroutine outlived the abandon grace and whose final status was decided at
// abandonment, to be written when the goroutine returns (the exit monitor)
// or by Shutdown if the process exits first. userCanceled is set first, so
// either writer that already loaded the old decision still turns an
// interrupted_* status into "canceled" (settleInterrupted, Shutdown). It
// reports whether that settles the cancel without writing the row:
//   - decided "canceled" (a user cancel, a watchdog kill or a timeout) and
//     recorded as v3 stopping (h.stoppingRecorded): the run is already being
//     canceled. Its row keeps reading "running" until the goroutine returns
//     -- what a stopping run is (05-PR4), so op.terminal and the v3
//     goroutine_returned event come when it really ends -- and a crash before
//     then leaves it to the boot sweep, which keeps a user or timeout stop's
//     outcome. True. When markStopping could not record the stop (it is best
//     effort), nothing durable says the run was canceled, so false: the row
//     is written "canceled" now, as before 05-PR4.
//   - decided interrupted_* (a scan stand-down quiesce): the cancel changes
//     the outcome. The decision is replaced with "canceled", and false, so
//     the row is written "canceled" now as well: a crash before the goroutine
//     returns would otherwise leave a quiesce stop, which the boot sweep
//     resumes, and the scan the user canceled would run again. The row then
//     goes terminal while the goroutine still runs; durability of the cancel
//     is the reason.
//   - no decided status (a zombie from the shutdown branch): false; the row
//     is written now, as before 05-PR4.
func (r *Registry) cancelStoppingRun(opID string, h *runHandle) bool {
	h.userCanceled.Store(true)
	for {
		cur := h.zombieFinal.Load()
		if cur == nil {
			return false
		}
		if cur.status == "canceled" {
			if !h.stoppingRecorded.Load() {
				return false
			}
			r.logger.Info("registry: cancel of a run already stopping as canceled; its row is written when its goroutine returns",
				"op_id", logger.SanitizeLogValue(opID))
			return true
		}
		msg := "canceled by user while the run was stopping (its goroutine had not exited yet)"
		if h.zombieFinal.CompareAndSwap(cur, &zombieOutcome{status: "canceled", msg: &msg, outcome: opsmetrics.OutcomeCanceled}) {
			return false
		}
	}
}

// cancelStoreError answers a store failure in Cancel's row follow-up. When
// this call already stopped a running run (cancelLiveHandle on a handle that
// had claimed its row: fence revoked, userCanceled set, context canceled), the
// cancel has happened and the run records "canceled" itself when it ends, so
// the failure is logged and Cancel succeeds: reporting it as a failed cancel,
// or a 404 for an unreadable row, would tell the user a stopped run is still
// going. Otherwise -- no handle, a zombie, a stub, or a full handle whose run
// had not claimed its row yet (it could still fail its own claim and leave the
// row queued, to be run later by a fresh attempt with no cancel flag) -- the
// store error is the cancel's error.
func (r *Registry) cancelStoreError(opID string, in cancelIntent, err error) error {
	if in.stopped {
		r.logger.Warn("registry: canceled a running op, but the row follow-up failed; the run records its own canceled status",
			"op_id", logger.SanitizeLogValue(opID), "error", err)
		return nil
	}
	return fmt.Errorf("registry: cancel op %s: %w", opID, err)
}

// handleForCancel looks up opID's in-process handle for Cancel. A dispatcher
// STUB handle (nil cancel: the op sits in the buffered nextRun channel, no
// context to cancel yet) is flagged with queuedCancel under the same lock the
// worker uses when overwriting the stub (see executeRun), so the worker is
// guaranteed to observe the flag and skip the run.
func (r *Registry) handleForCancel(opID string) (h *runHandle, running bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, running = r.running[opID]
	if running && h.cancel == nil {
		h.queuedCancel = true
	}
	return h, running
}

// cancelLiveHandle stops a live run (non-nil cancel, not a zombie): it
// withdraws the write permit, records the user's intent, then cancels the
// run's context.
func (r *Registry) cancelLiveHandle(opID string, h *runHandle) {
	r.logger.Info("registry: canceling running op", "op_id", logger.SanitizeLogValue(opID))
	// Withdraw the write permit first, so the run cannot write in the
	// window between seeing ctx.Done() and returning (cancelIfActive
	// revokes too; the explicit call keeps the order visible here).
	h.fence.revoke()
	// Record the INTENT before canceling. The run may take seconds to
	// notice its context and reach its terminal switch, by which time a
	// shutdown may already be in progress; without this the run would be
	// recorded as shutdown-interrupted and resurrected on the next boot.
	h.userCanceled.Store(true)
	h.cancelIfActive()
}

// isTerminalStatus reports whether a v2 row status means the op is finished
// for good and there is nothing left to cancel or resume: state.Props.Terminal,
// the same strict allowlist database.isTerminalV2Status uses. An unlisted status
// is treated as live (cancellable), which is the safe direction for a cancel —
// the cost of being wrong is an extra terminal write, not a row the resume
// sweep still owns.
func isTerminalStatus(status string) bool {
	return state.IsTerminal(status)
}

// Discard deletes a persisted operation row that nothing is still executing:
// the row, its indexes, checkpoint state, logs and errors, through
// OpsV2Store.DeleteOperationV2. It is the "get this out of my list for good"
// action behind DELETE /operations/v2/:id/record — the Activity page's
// Discard button.
//
// Why this exists next to Cancel: Cancel moves a live row to "canceled" and
// answers ErrOpNotFound for a row that is already finished, which is correct
// for a cancel but left the user with no way to remove the finished rows.
// On 2026-09-10 the resume sweep had marked twelve orphaned runs
// interrupted_dropped after a restart; the Discard button called Cancel,
// the server answered 404 fifteen times, and the rows stayed.
//
// Only a row in discardableStatuses is deleted: every terminal status plus
// the interrupted_* family the resume sweep might otherwise re-queue on the
// next boot (deleting it removes it from ListResumableOperationsV2's
// candidate set as a side effect). An explicit allow-list, not a deny-list
// of queued/running/waiting_deps: a status added later is refused until
// someone decides it is safe to delete, which is the direction whose cost is
// a 409, not a lost run. Anything else — and a row with a live in-process
// handle — is refused with ErrOpActive. Deleting a queued row's queue-index
// entry would silently drop a run the dispatcher was about to pick up, and a
// worker that still holds the id would go on writing progress and logs to
// keys nothing reads. Unknown id → ErrOpNotFound.
//
// The status check is made by the store, under the same mutex as every
// status write (compare-and-delete), not here: a stand-down release
// re-queues an interrupted_quiesced scan at runtime (resumeQuiescedOp →
// ResetOperationV2ForResume), and a read-then-delete in this function could
// read "interrupted_quiesced", lose the race to that flip, and then delete
// the queue key of a run the UI had just announced as queued.
func (r *Registry) Discard(opID string) error {
	if r.hasLiveHandle(opID) {
		return fmt.Errorf("%w: op %s has a live run handle; cancel it before discarding", ErrOpActive, opID)
	}
	status, deleted, err := r.store.DeleteOperationV2(opID, discardableStatuses)
	if err != nil {
		return fmt.Errorf("registry: discard op %s: %w", opID, err)
	}
	if status == "" {
		return ErrOpNotFound
	}
	if !deleted {
		return fmt.Errorf("%w: op %s is %s; cancel it before discarding", ErrOpActive, opID, status)
	}
	r.logger.Info("registry: discarded persisted op", "op_id", logger.SanitizeLogValue(opID), "previous_status", status)
	return nil
}

// discardableStatuses is the allow-list Discard hands the store:
// state.Props.Discardable, i.e. the terminal statuses plus the interrupted_*
// family, which is finished from the user's point of view whether or not the
// resume sweep would have picked it up. "interrupted" and "interrupted_restart"
// are legacy spellings the UI still groups with the family.
var discardableStatuses = state.WithProp(func(p state.Props) bool { return p.Discardable })

// hasLiveHandle reports whether opID currently has an in-memory run handle
// (stub or full). Used by EnqueueOp's ConcurrencyKey dedupe to distinguish a
// genuinely running op from a stale "running" DB row.
//
// A zombie handle (goroutine outlived the abandon grace) counts as live. Since
// 05-PR4 a zombie's row stays "running" until its goroutine returns (v3
// stopping), so EnqueueOp's dedupe skips it explicitly (isZombie) rather than
// relying on the row having left the active set. Discard refuses a zombie's
// row until the goroutine exits, which is intended: the run may still be
// writing progress and logs under that id.
func (r *Registry) hasLiveHandle(opID string) bool {
	r.mu.RLock()
	_, ok := r.running[opID]
	r.mu.RUnlock()
	return ok
}

// isZombie reports whether opID's handle is a zombie: its run was stopped and
// its goroutine outlived the abandon grace, so the run is v3 "stopping" and
// its row still reads "running".
func (r *Registry) isZombie(opID string) bool {
	r.mu.RLock()
	h, ok := r.running[opID]
	r.mu.RUnlock()
	return ok && h != nil && h.zombie.Load()
}

// AbandonedCount returns the current number of abandoned goroutines for a
// plugin. Used by tests and metrics; the dispatcher uses isBlocked internally.
func (r *Registry) AbandonedCount(plugin string) int {
	return r.abandoned.countFor(plugin)
}

// GetCurrentItem returns the last SetCurrentItem label for a running operation.
// Returns empty string if the op is not running or no label has been set.
// A zombie still answers its last label. Its row reads "running" until its
// goroutine returns (v3 stopping, 05-PR4), so the handlers that ask for rows
// they list as running show the item a stopped run was on when it stopped
// responding, which is where it is stuck.
func (r *Registry) GetCurrentItem(opID string) string {
	r.mu.RLock()
	h, ok := r.running[opID]
	r.mu.RUnlock()
	if !ok {
		return ""
	}
	return h.getCurrentItem()
}

// IsRunning reports whether a worker in THIS process holds a live run handle
// for opID. A row whose status reads "running" but has no handle is left over
// from a crash or restart, and nothing will produce its results until the
// resume sweep re-dispatches it. A zombie (goroutine outlived the abandon
// grace) reports true: its goroutine is still running in this process.
func (r *Registry) IsRunning(opID string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.running[opID]
	return ok
}

// ActiveDefs returns all registered OperationDefs.
func (r *Registry) ActiveDefs() []OperationDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]OperationDef, 0, len(r.defs))
	for _, d := range r.defs {
		out = append(out, d)
	}
	return out
}

// Def returns the registered OperationDef for the given ID, if any. A former
// (renamed) ID resolves to its canonical def, whose ID field is the canonical
// ID -- so def.ID != id tells the caller it was given an alias. Def does not
// count toward the deprecation metric: it also serves display lookups for
// stored history rows, which are not new uses of the old ID.
func (r *Registry) Def(id string) (OperationDef, bool) {
	return r.lookupDef(id)
}

// ErrShutdown is the cause Shutdown cancels running ops with; read it with
// context.Cause or lifecycle.IsShutdown. It is lifecycle.ErrShutdown, re-exported
// so callers that already import the registry need nothing else.
var ErrShutdown = lifecycle.ErrShutdown

// Shutdown drains the worker pool. On timeout it marks remaining running ops
// as interrupted per their ResumePolicy and returns.
func (r *Registry) Shutdown(ctx context.Context) error {
	r.logger.Info("registry: shutting down")
	// Deregister from the live-registry tracker on return: once Shutdown has
	// run, ShutdownAllForStore must not re-drain this registry.
	defer untrackLiveRegistry(r)
	// Unregister the ops.inflight callback and the ops.zombies source on every
	// return path so a registry created per test cannot leak either into the
	// next one.
	defer r.unregisterOpsGauges()
	// Flip the shutdown flag before canceling handles so the abandoned-run
	// watchdog (in worker.go executeRun) refuses to spawn replacement
	// workers. Without this, a replacement worker is born just as the
	// embedded Pebble store is closing, and its next DB write panics
	// with "pebble: closed".
	r.shuttingDown.Store(true)

	// Stop all batch debounce timers. Subjects remain journaled; the next
	// Start() will reload them. We do NOT dispatch during shutdown because
	// InsertOperationV2 after db.Close() panics (the "pebble: closed" issue).
	r.batchStopAllTimers()

	// Stop a pending scan stand-down grace timer so it cannot re-queue a scan
	// into a closing store. The quiesced scan row stays interrupted_quiesced
	// with no marker, which the next startup's resume sweep re-queues.
	r.stopScanStandDownGrace()

	// Claims still waiting in nextRun never ran; give them back as queued
	// rows now rather than leaving stubs for the drain below to wait on.
	r.releaseQueuedClaimsForShutdown()

	// Gather running ops.
	r.mu.Lock()
	handles := make([]*runHandle, 0, len(r.running))
	for _, h := range r.running {
		handles = append(handles, h)
	}
	r.mu.Unlock()

	// Cancel all running ops, with ErrShutdown as the cause so a
	// ResumeRestart op can leave external work (an OpenAI batch) running for
	// its resumed run instead of treating this as an operator cancel.
	for _, h := range handles {
		h.cancelWithCause(ErrShutdown)
	}

	// Wait until context expires or all workers drain.
	done := make(chan struct{})
	go func() {
		// Poll until no running ops remain. Each round first releases any
		// claim that reached nextRun since the last round (a dispatch cycle
		// that claimed before the flag flipped can still send afterwards), so
		// a stub with no worker left to drop it cannot hold the drain open
		// until ctx expires.
		for {
			r.releaseQueuedClaimsForShutdown()
			r.mu.RLock()
			n := len(r.running)
			r.mu.RUnlock()
			if n == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		close(done)
	}()

	var shutdownErr error
	// stamped lists the rows the timeout branch below gave a final status,
	// with that status, so their ends are counted after the goroutine wait
	// (countShutdownStamps) unless the run's own exit counted first.
	var stamped []shutdownStamp
	select {
	case <-done:
		r.logger.Info("registry: all workers drained")
	case <-ctx.Done():
		// Mark remaining as interrupted. A stub (cancel == nil) is not a run:
		// its claim was made but no worker ever started it, so its row is
		// still "queued" and must stay that way -- stamping it interrupted_*
		// turned a never-run ResumeDrop op into interrupted_dropped, losing
		// it. Release the claim instead. Deleting during range is safe in Go.
		r.mu.Lock()
		for opID, h := range r.running {
			if h.cancel == nil {
				r.releaseRunHandleLocked(opID)
				continue
			}
			// A genuinely abandoned zombie (slot already released) is
			// "stopping" (05-PR4): its row reads "running" and its final
			// status, decided at abandonment by finalStatusForCanceledRun, is
			// waiting on the handle for the goroutine to return. The process
			// is exiting first, so write that decided status now. Stamping
			// interrupted_* from the ResumePolicy instead would make a
			// deliberately stopped run resumable on the next boot -- the
			// stuck -> cancel -> resume loop; leaving the row "running" would
			// do the same through the boot sweep. A compare-and-set from
			// "running", so a cancel that already wrote "canceled" stands.
			// A user cancel that landed after the status was decided turns an
			// interrupted_* status into "canceled" here, as settleInterrupted
			// does for the exit monitor's write (Cancel sets userCanceled
			// before it touches zombieFinal, and may reach a handle that was
			// not yet flagged as a zombie). goroutineWG below still waits
			// (bounded) for its goroutine; if the goroutine returns first,
			// the monitor's compare-and-set from "running" finds this status,
			// keeps it, publishes op.terminal again (harmless, as for the
			// stamp below) and tells the dependency scheduler again. Shutdown
			// tells it once itself for every final stamp (notifyStampedDeps,
			// after the lock is released), because a goroutine that never
			// returns never tells it, and a dependent then sat in
			// waiting_deps. A zombie from the shutdown branch has no decided
			// status and is stamped as before.
			if h.slotReleased {
				if out := h.zombieFinal.Load(); out != nil {
					status, msg := out.status, out.msg
					if h.userCanceled.Load() && strings.HasPrefix(status, "interrupted_") {
						m := "canceled by user while the run was being interrupted"
						status, msg = "canceled", &m
					}
					now := time.Now().UTC()
					applied, err := r.store.UpdateOperationV2StatusIf(opID, "running", status, nil, &now, msg)
					switch {
					case err != nil:
						r.logger.Warn("registry: shutdown timeout: could not record a stopping zombie's final status",
							"op_id", opID, "status", status, "error", err)
					case applied:
						r.logger.Warn("registry: shutdown timeout: recorded a stopping zombie's final status",
							"op_id", opID, "status", status)
						r.publishOpTerminal(opID, h.defID, status)
						stamped = append(stamped, shutdownStamp{h: h, status: status, msg: msg})
					}
				}
				continue
			}
			h.abandoned = true
			// A run that hit its def's Timeout is stamped a timeout
			// ("canceled" with the state.TimeoutPrefix message, v3
			// timed_out), and a run the user canceled is stamped "canceled";
			// neither is resumable. The deadline comes first, as in
			// finalStatusForCanceledRun. Stamping a timed-out run
			// interrupted_* lost the deadline and made it resumable, so the
			// next boot ran it again. Cancel set userCanceled and left the row
			// to the run, which will not write it now. The stamp is a
			// compare-and-set from "running", so it leaves a row Cancel
			// already wrote "canceled" (a shutdown-branch zombie), and a
			// pre-claim handle's "queued" row, alone.
			status := interruptedStatus(h.resumePolicy)
			var msg *string
			switch {
			case h.deadlineHit.Load():
				status = "canceled"
				m := state.TimeoutPrefix + " run exceeded its timeout; the server shut down before its goroutine returned"
				msg = &m
			case h.userCanceled.Load():
				status = "canceled"
			}
			now := time.Now().UTC()
			applied, err := r.store.UpdateOperationV2StatusIf(opID, "running", status, nil, &now, msg)
			switch {
			case err != nil:
				r.logger.Warn("registry: shutdown timeout: could not stamp a run that did not drain",
					"op_id", opID, "status", status, "error", err)
			case !applied:
				r.logger.Info("registry: shutdown timeout: run's row is no longer running; left as it is",
					"op_id", opID, "status", status)
			default:
				r.logger.Warn("registry: shutdown timeout: stamped a run that did not drain",
					"op_id", opID, "status", status)
				stamped = append(stamped, shutdownStamp{h: h, status: status, msg: msg})
				if status == "canceled" {
					// The run may never write its own terminal status now (a
					// zombie, or the process exits first), and the legacy twin
					// and the UI bell follow op.terminal. A second publish by
					// the worker, if it does return, is harmless.
					r.publishOpTerminal(opID, h.defID, "canceled")
				}
			}
		}
		r.mu.Unlock()
		r.logger.Warn("registry: shutdown timeout; stamped the runs that did not drain")
		shutdownErr = ctx.Err()
		// Outside r.mu (notifyDepFailed takes it) and before notifyStopped
		// is set below (it enrolls in goroutineWG, which the wait below then
		// covers).
		r.notifyStampedDeps(stamped)
	}

	// Cancel the internal context to stop the dispatcher, watchdog, and any
	// workers that are idle or finishing their current run. Then wait for all
	// goroutines to fully exit before returning — this guarantees callers can
	// safely close the underlying store immediately after Shutdown returns,
	// without racing against goroutines that are still making DB calls.
	if r.cancelFn != nil {
		r.cancelFn()
	}
	// Join the DepsScheduler sweep-ticker goroutine explicitly before returning.
	// The tick goroutine reads the store via SweepTick → ListWaitingDepsOps; the
	// generic goroutineWG.Wait() below abandons stragglers after its 2s escape,
	// which would let the caller close the store while a sweep is mid-iteration
	// (panic "pebble: closed", PEBBLE-CLOSED-SWEEPTICK-RESIDUAL). The gate in the
	// tick loop guarantees no NEW sweep starts once the context is canceled, so
	// this join blocks only on at most one in-flight sweep — a single, finite
	// ListWaitingDepsOps scan plus per-op promotions. The join is UNCONDITIONAL:
	// under heavy parallel-suite load a sweep can outlive both the caller ctx
	// and the 2s escape below, and returning early lets the caller close the
	// store under the still-running sweep. The 2s escape exists for stuck op
	// goroutines, not the sweeper. A warn is logged if the join is unexpectedly
	// slow so a genuinely wedged store read stays visible.
	if r.sweepStopped != nil {
		slowJoin := time.NewTimer(5 * time.Second)
		select {
		case <-r.sweepStopped:
		case <-slowJoin.C:
			r.logger.Warn("registry: still waiting on in-flight deps sweep before shutdown")
			<-r.sweepStopped
		}
		slowJoin.Stop()
	}
	// Reject any further dep-notify enrollment before we wait, so a worker
	// finishing its last op during teardown cannot Add to goroutineWG after the
	// Wait below has started. The op's terminal status is already persisted; the
	// next Start()'s SweepTick re-evaluates any waiting_deps ops for the subject.
	r.mu.Lock()
	r.notifyStopped = true
	r.mu.Unlock()
	goroutinesDone := make(chan struct{})
	go func() {
		r.goroutineWG.Wait()
		close(goroutinesDone)
	}()
	select {
	case <-goroutinesDone:
		r.logger.Info("registry: all goroutines exited")
	case <-time.After(2 * time.Second):
		r.logger.Warn("registry: goroutines did not exit within 2s; proceeding")
	}
	// A run's reporter can still be writing: its handle leaves r.running before
	// its flush loop is joined, and the 2s above may not cover the last write.
	r.joinReporters(ctx)
	r.countShutdownStamps(stamped)
	// Last, flush and stop the Activity Log mirror. It runs after the op
	// goroutines are gone so their final lines are drained, and it must finish
	// before Shutdown returns because the server closes the activity store
	// right after (server_lifecycle.go). Any op that outlived the 2s escape
	// above and logs later has its mirror line dropped and counted, not
	// written into a closing store.
	r.mu.RLock()
	mirror := r.activityMirror
	r.mu.RUnlock()
	if mirror != nil {
		mirror.Stop()
	}
	return shutdownErr
}

// shutdownStamp is a row Shutdown's timeout branch gave a final status.
type shutdownStamp struct {
	h      *runHandle
	status string
	msg    *string
}

// notifyStampedDeps tells the dependency scheduler about every row Shutdown
// stamped with a final status (a timeout, a user cancel, a zombie's decided
// status, interrupted_dropped): the run's own exit, which normally does it,
// may never come. A pause (interrupted_quiesced) is not an end: the resumed
// attempt reports its own, so it tells nothing. A run whose goroutine does
// return tells the scheduler a second time; OnOpFailed and OnOpCompleted are
// idempotent for a dependent already moved.
func (r *Registry) notifyStampedDeps(stamped []shutdownStamp) {
	for _, st := range stamped {
		msg := ""
		if st.msg != nil {
			msg = *st.msg
		}
		if _, final := opsmetrics.OutcomeFor(st.status, msg); !final {
			continue
		}
		r.notifyDepTerminal(st.status, &queuedRun{opID: st.h.id, defID: st.h.defID, params: st.h.params})
	}
}

// countShutdownStamps counts the end of each run Shutdown stamped whose own
// exit has not counted it. A run whose goroutine returned during the wait
// above counted its end itself (the worker's write found the stamp and kept or
// replaced it), and endCounted makes this a no-op for it; a run still running
// will never count it, and the next boot does not either: the row is no longer
// "running", so the boot sweep does not touch it. An interrupted_quiesced
// stamp is a pause and counts nothing.
func (r *Registry) countShutdownStamps(stamped []shutdownStamp) {
	for _, st := range stamped {
		msg := ""
		if st.msg != nil {
			msg = *st.msg
		}
		if outcome, ok := opsmetrics.OutcomeFor(st.status, msg); ok {
			r.recordRunEnd(st.h, st.h.defID, outcome)
		}
	}
}

// writeStrike appends a strike record to op_strikes_v2 and logs it.
func (r *Registry) writeStrike(opID, defID, plugin, kind, message string) {
	details := fmt.Sprintf(`{"plugin":%q,"message":%q}`, plugin, message)
	row := database.OpStrikeV2Row{
		DefID:       defID,
		OperationID: opID,
		Kind:        kind,
		Details:     details,
		OccurredAt:  time.Now().UTC(),
	}
	if err := r.store.InsertOpStrikeV2(row); err != nil {
		r.logger.Warn("registry: failed to write strike", "op_id", opID, "kind", kind, "error", err)
	}
	r.logger.Warn("registry: strike recorded", "op_id", opID, "def_id", defID, "kind", kind, "message", message)
}

// pingDispatch sends a non-blocking signal to the dispatch channel.
func (r *Registry) pingDispatch() {
	select {
	case r.dispatch <- struct{}{}:
	default:
	}
}

// releaseRunHandle removes a handle from the running map and releases
// the concurrency key if held.
func (r *Registry) releaseRunHandle(opID string) {
	r.mu.Lock()
	r.releaseRunHandleLocked(opID)
	r.mu.Unlock()
	r.pingDispatch()
}

// releaseRunHandleLocked is releaseRunHandle's accounting for callers that
// already hold r.mu. It does not ping the dispatcher.
func (r *Registry) releaseRunHandleLocked(opID string) {
	h, ok := r.running[opID]
	if !ok {
		return
	}
	delete(r.running, opID)
	// A zombie gave its slot back at abandonment (releaseSlotKeepKeyLocked);
	// decrementing again would let one more run of the plugin start than
	// max_concurrent allows.
	if h.plugin != "" && !h.slotReleased {
		r.pluginRunning[h.plugin]--
		if r.pluginRunning[h.plugin] < 0 {
			r.pluginRunning[h.plugin] = 0
		}
	}
	if h.concurrencyKey != "" {
		if holder, held := r.concurrencyKeys[h.concurrencyKey]; held && holder == opID {
			delete(r.concurrencyKeys, h.concurrencyKey)
		}
	}
}

// releaseSlotKeepKeyLocked gives back a zombie's worker slot (its
// pluginRunning count) while leaving its handle in r.running, and with it the
// ConcurrencyKey entry and the declared write set. Called once at genuine
// abandonment; the handle itself is released by the exit monitor when the
// goroutine returns (releaseRunHandleLocked, which then skips the slot).
// Caller holds r.mu. Idempotent.
func (r *Registry) releaseSlotKeepKeyLocked(opID string) {
	h, ok := r.running[opID]
	if !ok || h.slotReleased {
		return
	}
	if h.plugin != "" {
		r.pluginRunning[h.plugin]--
		if r.pluginRunning[h.plugin] < 0 {
			r.pluginRunning[h.plugin] = 0
		}
	}
	h.slotReleased = true
}

// ZombieInfo describes a run whose goroutine outlived the abandon grace.
type ZombieInfo struct {
	OpID  string
	DefID string
	Key   string // the held ConcurrencyKey ("" when none)
	Since time.Time
}

// Zombies lists the runs whose goroutine outlived the abandon grace and has
// not returned yet, oldest first. Their handles stay in r.running, holding
// their ConcurrencyKey and write set, until the goroutine exits.
func (r *Registry) Zombies() []ZombieInfo {
	r.mu.RLock()
	var out []ZombieInfo
	for _, h := range r.running {
		if h == nil || !h.zombie.Load() {
			continue
		}
		out = append(out, ZombieInfo{OpID: h.id, DefID: h.defID, Key: h.concurrencyKey,
			Since: time.Unix(0, h.zombieSince.Load()).UTC()})
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].OpID < out[j].OpID
	})
	return out
}

// ZombieCount is len(Zombies()) without building the list. It is the
// registry's ops.zombies source (registerOpsGauges).
func (r *Registry) ZombieCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, h := range r.running {
		if h != nil && h.zombie.Load() {
			n++
		}
	}
	return n
}

// releaseQueuedClaimsForShutdown empties the nextRun buffer without blocking
// and releases each claim it held, writing NO status. Shutdown calls it after
// setting shuttingDown, and on every drain poll.
//
// A claim in nextRun has never run: its handle is still the dispatcher's stub
// (cancel == nil) and its row still reads "queued", which is the true state
// and what the next Start dispatches. Left in the buffer, the claim would sit
// in r.running with no worker to pick it up if the workers are gone (a worker
// exits after abandoning a run), so the drain poll would wait out the whole
// shutdown context, and the timeout path would then stamp a never-run row
// interrupted_* -- interrupted_dropped for a ResumeDrop op, which loses it.
// A worker that receives a claim first drops it through executeRun's shutdown
// gate instead; the channel hands each claim to exactly one of the two.
//
// Only a stub is released: a full handle means a worker owns the run.
// A claim the user canceled while queued is released the same way; Cancel
// already moved its row to canceled.
func (r *Registry) releaseQueuedClaimsForShutdown() int {
	released := 0
	for {
		select {
		case qr := <-r.nextRun:
			r.mu.Lock()
			if h, ok := r.running[qr.opID]; ok && h.cancel == nil {
				r.releaseRunHandleLocked(qr.opID)
				released++
			}
			r.mu.Unlock()
		default:
			if released > 0 {
				r.logger.Info("registry: released queued claims at shutdown; rows stay queued for the next start",
					"count", released)
			}
			return released
		}
	}
}

// --- Helpers ---

func resumePolicyName(p ResumePolicy) string {
	switch p {
	case ResumeRestart:
		return "restart"
	case ResumeRequeue:
		return "requeue"
	case ResumeDrop:
		return "drop"
	case ResumeAsk:
		return "ask"
	default:
		return "unspecified"
	}
}

func interruptedStatus(p ResumePolicy) string {
	switch p {
	case ResumeDrop:
		return "interrupted_dropped"
	default:
		return "interrupted_quiesced"
	}
}

func triggersToNames(subs []EventSubscription) []string {
	names := make([]string, len(subs))
	for i, s := range subs {
		names[i] = s.EventName
	}
	return names
}

func phaseNames(phases []Phase) []string {
	names := make([]string, len(phases))
	for i, p := range phases {
		names[i] = p.Name
	}
	return names
}

// registerOpsGauges registers the ops.inflight / ops.progress_age /
// ops.progress_timeout callback over r.running, the authoritative set of runs
// holding a slot, and ZombieCount as an ops.zombies source (05-PR2). Both are
// read at collection time under r.mu, so there is no counter pair whose missed
// decrement could leave a permanent false in-flight run (and a false
// OpStalledV2 alert) or a zombie that never clears. Idempotent until
// unregisterOpsGauges. Each Registry registers its own; the recorder sums the
// zombie sources, so several registries on one provider (tests) add up.
//
// Lock order: only inflightMu is held here, never r.mu (see the inflightMu
// field comment).
func (r *Registry) registerOpsGauges() {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if r.inflightUnreg == nil {
		r.inflightUnreg = r.ops.RegisterInflight(r.inflightByDef)
	}
	if r.zombieUnreg == nil {
		r.zombieUnreg = r.ops.RegisterZombies(func() int64 { return int64(r.ZombieCount()) })
	}
}

// unregisterOpsGauges removes what registerOpsGauges registered.
func (r *Registry) unregisterOpsGauges() {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if r.inflightUnreg != nil {
		r.inflightUnreg()
		r.inflightUnreg = nil
	}
	if r.zombieUnreg != nil {
		r.zombieUnreg()
		r.zombieUnreg = nil
	}
}

// inflightByDef reports, per (def, plugin), the runs holding a slot and the
// progress age of the most idle executing one. The age uses the watchdog's
// clock and its order of evidence (watchdog.go): the run's last
// UpdateProgress stamp, else the start of its attempt. A dispatcher stub
// handle has neither stamp (no worker has picked the run up), so it counts as
// in flight but contributes no age; computing now - 0 for it would read as a
// decades-long stall on every run queued behind a saturated pool.
//
// ProgressTimeout is the def's effective watchdog budget, resolved by the
// watchdog's own effectiveProgressTimeout, so
// the stall alert judges a LivenessNone def that declares 2h of silence
// against 2h rather than a flat 30m. A def that no longer resolves gets the
// default. The def is read with lookupDefLocked under the r.mu.RLock this
// function already holds: lookupDef would take r.mu.RLock a second time, and a
// recursive RLock deadlocks once a writer is queued between the two.
func (r *Registry) inflightByDef() map[opsmetrics.InflightKey]opsmetrics.InflightStat {
	now := r.livenessClock()
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[opsmetrics.InflightKey]opsmetrics.InflightStat, len(r.running))
	for _, h := range r.running {
		// A genuinely abandoned zombie stays in r.running to hold its key,
		// but it gave its slot back and its row is terminal: it is not in
		// flight, and its ever-growing progress age would fire OpStalledV2 on
		// a run already stopped. Zombies are counted by ZombieCount (the
		// ops.zombies gauge, registerOpsGauges).
		if h.slotReleased {
			continue
		}
		k := opsmetrics.InflightKey{DefID: h.defID, Plugin: h.plugin}
		st := out[k]
		st.Runs++
		if st.ProgressTimeout == 0 {
			def, _ := r.lookupDefLocked(h.defID) // zero def -> the default
			st.ProgressTimeout = effectiveProgressTimeout(def)
		}
		ts := h.lastProgressAt.Load()
		if ts == 0 {
			ts = h.attemptStartedAt.Load()
		}
		if ts != 0 {
			st.ProgressAge = max(st.ProgressAge, max(0, now.Sub(time.Unix(0, ts))))
		}
		out[k] = st
	}
	return out
}

// sameActorAndPermissions reports whether the request described by eopts comes
// from the account, with the permission set, that started the active row op: the
// same actor id (none counts as none) and the same set of permissions (order
// ignored; a set that was never recorded is not the same as an empty one). It is
// what DedupeSameActorOnly compares.
func sameActorAndPermissions(op database.OperationV2Row, eopts *EnqueueOptions) bool {
	rowActor := ""
	if op.ActorUserID != nil {
		rowActor = *op.ActorUserID
	}
	if rowActor != eopts.ActorUserID {
		return false
	}
	if (op.ActorPermissions == nil) != (eopts.ActorPermissions == nil) {
		return false
	}
	a := slices.Clone(op.ActorPermissions)
	b := slices.Clone(eopts.ActorPermissions)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
