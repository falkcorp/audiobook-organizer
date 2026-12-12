// file: core/internal/executor/options.go
// guid: 0e70fc5b-cdb1-48ee-bd63-a7f133df6d3b

package executor

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"time"

	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/sdnotify"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// DefaultStandDownLease is the stand-down hold's lease when core.tasks.standdown_lease
// is not set: how long a hold lives without a renewal (5m, as HEAD's). It is the one
// value the executor's own default and the kernel's core.tasks section default both
// use, so the section's default can never differ from what a bare Config gets.
const DefaultStandDownLease = 5 * time.Minute

// Config carries the core.tasks.* values of 05-tasks §5T.10 that the
// executor reads. A zero field takes the key's default. The kernel fills it
// from core config at F5 (F3-01 owns the section); until then hello and
// coretest pass it directly. Hot keys are re-read through Reconfigure.
type Config struct {
	Workers               int                           // core.tasks.workers (8); restart
	SystemWorkers         int                           // core.tasks.system_workers (2), reserved for PrioritySystem; restart
	CPUSlots              int                           // core.tasks.cpu_slots (NumCPU); hot: resizes the semaphore for new acquisitions
	Kinds                 map[tasks.Kind]tasks.KindDial // core.tasks.kinds; hot (next item dispatch)
	ShutdownDrain         time.Duration                 // core.tasks.shutdown_drain (10s); hot
	ShutdownExtendMax     time.Duration                 // core.tasks.shutdown_extend_max (60s); hot
	MinCheckpointInterval time.Duration                 // core.tasks.min_checkpoint_interval (30s); hot
	MaxYields             int                           // core.tasks.max_yields (1000); hot
	ZombieCap             int                           // core.tasks.zombie_cap (4 per module); hot
	StandDownLease        time.Duration                 // core.tasks.standdown_lease (DefaultStandDownLease); hot
	IdempotencyTTL        time.Duration                 // core.tasks.idempotency_ttl (7d); hot
	ModuleMaxConcurrent   map[string]int                // modules.<id>.tasks.max_concurrent (0 = unlimited); hot

	// Not config keys: fixed by 5T.4 and 5T.3.6, settable for tests.
	DispatchTick     time.Duration // 100ms
	WatchdogInterval time.Duration // 30s
	ProgressInterval time.Duration // 1s: the per-run writer's progress-tick throttle
	MaxAttempts      int           // 10: consecutive restarts without progress before restart_loop (resume.go)
}

// withDefaults returns c with every zero field set to its default.
func (c Config) withDefaults() Config {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	defInt := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	defInt(&c.Workers, 8)
	if c.SystemWorkers <= 0 {
		c.SystemWorkers = 2
	}
	c.SystemWorkers = min(c.SystemWorkers, max(c.Workers-1, 0))
	defInt(&c.CPUSlots, runtime.NumCPU())
	def(&c.ShutdownDrain, 10*time.Second)
	def(&c.ShutdownExtendMax, 60*time.Second)
	def(&c.MinCheckpointInterval, 30*time.Second)
	defInt(&c.MaxYields, 1000)
	defInt(&c.ZombieCap, 4)
	def(&c.StandDownLease, DefaultStandDownLease)
	def(&c.IdempotencyTTL, 7*24*time.Hour)
	def(&c.DispatchTick, 100*time.Millisecond)
	def(&c.WatchdogInterval, 30*time.Second)
	def(&c.ProgressInterval, time.Second)
	defInt(&c.MaxAttempts, 10)
	c.Kinds = maps.Clone(c.Kinds)
	c.ModuleMaxConcurrent = maps.Clone(c.ModuleMaxConcurrent)
	return c
}

// Manifest is what the executor needs of one module manifest (06): whether
// the module is enabled (held runs, 5T.3.11), the kinds its ledger declares
// (TaskLedger: kinds a disabled module's stored runs may carry) and the
// foreign or core kinds its system actor may start (TaskStarts, SEC2-15).
type Manifest struct {
	Module     string
	Enabled    bool
	TaskLedger []tasks.Kind
	TaskStarts []tasks.Kind
}

// Principal resolves the caller of a Client method from ctx: the stamped
// actor and its permission checker (06 COR-21). ok is false outside a
// request; the start then acts as req.Actor, as a kernel-internal start does.
type Principal func(ctx context.Context) (actor tasks.Actor, who rbac.Checker, ok bool)

// Options builds an executor. Stores is required; every other field has a
// default. Names coined by F2-03 (seams.d/F2-03.md).
type Options struct {
	Config Config

	// Stores are the run, clock, pause and stand-down stores (NativeStores
	// over c/tasks/, 5T.3.13).
	Stores tasks.Stores
	// NewBatch opens the indexed batch the executor's own builds commit;
	// nil: Stores.Runs' NewBatch (NativeStores offers one).
	NewBatch func() *storage.Batch
	// Keyspace is c/tasks/'s keyspace, for the HTTP start route's
	// idempotency records (idem/<kind>/<key>); nil refuses a start that
	// carries an IdempotencyKey.
	Keyspace *storage.Keyspace

	// Definitions are every registered kind (module and core); a
	// definition with problems (tasks.Problems) fails New.
	Definitions []tasks.Definition
	// Manifests decide held runs and the module system actor's TaskStarts.
	// A module with no manifest here is enabled.
	Manifests []Manifest
	// Catalog is the permission catalog the module system actor's checker
	// is built over (authz.ForSystem); nil: system actors hold nothing.
	Catalog *rbac.Catalog
	// Principal stamps Client calls; nil: every call acts as req.Actor
	// with no permission check beyond the system-actor rule.
	Principal Principal
	// WindowMembers lists the kinds window name would start now, in order
	// (the scheduler's Members). A start of a window kind (core.window.<name>)
	// by a caller with a checker must satisfy every member's Perms.Start,
	// because the window's run starts them as their own modules' system
	// actors: a holder of core:tasks.manage alone must not reach a member
	// kind through it. A nil func with a caller present refuses every window
	// start (fail closed); a start with no caller (the scheduler's StartIn)
	// is not checked. The kernel closes over Scheduler.Members (F2-16).
	WindowMembers func(window string) []tasks.Kind
	// StartCoRequirements are the app's start floors by kind
	// (app.Options.TaskStartCoRequirements, floor rows of registered kinds
	// only; P7 validated them): a fresh start of a floored kind must also
	// satisfy its floor, judged on its own after Perms.Start (floor.go). New
	// refuses an entry that is not AllOf over at least one scope or that names
	// no definition.
	StartCoRequirements map[tasks.Kind]rbac.Requirement
	// RunWhilePaused are the kinds the operator pause does not hold (F7-09
	// ruling R24; 05-tasks §5T.3.2 "What the operator pause holds"): system
	// upkeep that readiness waits on, which HEAD ran outside its task system
	// and so ran on a paused install. The kernel passes its derived-index
	// build kinds ("<module>.derived.<name>.build") and core.index.rebuild,
	// read from the registrations (kernel derivedRunWhilePaused), never
	// matched by name. Such a run is claimed while the executor is paused, and
	// its items pass the pause gate (tasks.RC.AwaitUnpaused) without parking;
	// every other kind still waits for Unpause. New refuses an entry that
	// names no definition.
	RunWhilePaused []tasks.Kind

	// Health is the readiness registry dispatch waits on (Common.Ready);
	// nil: every signal counts as ready.
	Health *health.Registry
	// Lanes are the registered lanes (5T.3.9).
	Lanes []tasks.Lane
	// ChangeSinks are the modules' journals, by module ID (5T.3.5).
	ChangeSinks map[string]tasks.ChangeSink
	// OnTerminal is called inside every terminal transition's batch
	// (5T.4 step 3, COR2-3); its error aborts that commit.
	OnTerminal func(ctx context.Context, b *storage.Batch, v tasks.RunView) error

	// Events is where the executor publishes core.task.run-changed.v1,
	// core.task.log-appended.v1 and core.task.finished.v1 after each run
	// commit (F5-18 slice E6b). It must publish as core: the kernel passes
	// its *events.Bus, or bus.Scope("core"); a Scope bound to a module is
	// refused by the bus, because core declares these topics. Nil publishes
	// nothing and costs nothing: nothing wires it before F4-08, and a nil
	// *events.Bus or zero events.Scope is a no-op too. Publication never
	// holds an executor lock and never blocks a commit (see publish.go).
	Events events.Publisher

	// sink replaces the bus as the destination of every emission: a test seam
	// (the executor package's tests read each emission with its run, kind and
	// event sequence). It is called from the drainer goroutine only.
	sink func(emission)

	// flushStart is the debounce flush's start seam (flushStarter in
	// debounce.go): who the run a flush enqueues is. Nil: flushRunStart, the
	// executor's own flush origin. A test seam like sink: a cell holds a flush
	// mid-start or reads what it was asked.
	flushStart flushStarter

	// Metrics is the core ops scope (<ns>.ops); InstrumentsOff creates no
	// instrument (ABO before F5, 05-tasks §5T.11). A nil scope with
	// instruments on is refused: the caller must say which it wants.
	Metrics        *metrics.Scope
	InstrumentsOff bool

	Logger *slog.Logger
	Now    func() time.Time
	// CommitRegion, when set, is entered around each WriteRuns commit and
	// its exit called once the commit returns: the crash-matrix kit's
	// labelled region for the executor's run writes (the kernel passes
	// bootseam.RegionOf over the boot's seams, LabelRunWrite). The executor
	// and the scheduler start at Run step (5), before readiness, so a fire
	// that lands then (an OnStart schedule's run, its claim and finish) is a
	// boot write the writer table must name (06 §6.5.1). nil, and so no
	// region, in every production boot.
	CommitRegion func() (exit func())
	// Getenv and ExtendTimeout are the systemd seam of shutdown (5T.4
	// step 4); nil: os.Getenv and sdnotify.ExtendTimeout.
	Getenv        func(string) string
	ExtendTimeout func(time.Duration) error
}

// errNoStores: Options.Stores.Runs is nil.
var errNoStores = errors.New("executor: Options.Stores.Runs is required")

// errNoScope: instruments on without a scope.
var errNoScope = errors.New("executor: Options.Metrics is nil and InstrumentsOff is false; pass the core ops scope or turn instruments off")

// batchOpener is NativeStores' run store's batch opener.
type batchOpener interface{ NewBatch() *storage.Batch }

func (o *Options) fill() error {
	if o.Stores.Runs == nil {
		return errNoStores
	}
	if !o.InstrumentsOff && o.Metrics == nil {
		return errNoScope
	}
	if o.NewBatch == nil {
		bo, ok := o.Stores.Runs.(batchOpener)
		if !ok {
			return errors.New("executor: Options.NewBatch is nil and Stores.Runs opens no batch")
		}
		o.NewBatch = bo.NewBatch
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.ExtendTimeout == nil {
		o.ExtendTimeout = sdnotify.ExtendTimeout
	}
	return nil
}

// Reconfigure applies the hot core.tasks.* keys of c to an executor built
// by New (cpu_slots resizes the semaphore for new acquisitions; the rest
// apply from their next read). Workers and SystemWorkers are restart-bound
// and keep their boot values. Name coined by F2-03.
func Reconfigure(x tasks.Executor, c Config) error {
	e, ok := x.(*executor)
	if !ok {
		return errors.New("executor: Reconfigure of an executor this package did not build")
	}
	cur := e.config()
	c = c.withDefaults()
	c.Workers, c.SystemWorkers = cur.Workers, cur.SystemWorkers
	e.cfg.Store(&c)
	e.cpu.resize(c.CPUSlots)
	e.wakeDispatcher()
	return nil
}
