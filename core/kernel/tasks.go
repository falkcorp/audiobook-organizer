// file: core/kernel/tasks.go
// guid: c41f7a09-5d2e-4e83-b6a1-9a0d3f8e7c25

package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/scheduler"
	"github.com/falkcorp/mediacore/internal/taskhttp"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// phaseP4c is the label of the native stores' build (06 §6.9). Recorded only
// when a store is open.
const phaseP4c = "P4c"

// labelDefUpsert is the crash-matrix region of the definition snapshot
// upsert, the one durable write the tasks wiring adds to the boot
// (crashmatrix.Rows: P7, "tasks").
const labelDefUpsert = "tasks.def.upsert"

// LabelTaskRunWrite is the crash-matrix region of the executor's run writes
// (executor.Options.CommitRegion: each WriteRuns commit). The executor and
// the scheduler start at Run step (5), before readiness, so an OnStart
// schedule's run (core.outbox.relay's, on a boot with the tasks and events
// switches) and its claim and finish can commit before the readiness record:
// boot writes the writer table names (crashmatrix.Rows, "Run (5) to (8)").
const LabelTaskRunWrite = "tasks.run.write"

// taskRunRegion is executor.Options.CommitRegion for a boot over ctx: the
// kit's region over the boot's seams, nil in production (no seams).
func taskRunRegion(ctx context.Context) func() func() {
	s := bootseam.From(ctx)
	if s == nil || s.Labels == nil {
		return nil
	}
	return func() func() { return bootseam.RegionOf(s, LabelTaskRunWrite) }
}

// taskOwnerSpec is the storage claim of core's task keyspace c/tasks/
// (05-tasks 5T.6.1): the run, debounce, schedule and idempotency guard
// families are Serialized. Like auditOwnerSpec it is appended to
// storageOwners, so the claim ledger gains the owner at the first P4b of a
// store (storage's own bookkeeping, one write).
func taskOwnerSpec() storage.OwnerSpec {
	return storage.OwnerSpec{Owner: taskstore.Owner, Spec: taskstore.StorageSpec(), Enabled: true}
}

// taskScheduler is what the kernel asks of the scheduler: its goroutine, its
// stop and the window members the executor's lanes read. *scheduler.Scheduler
// is the one production implementation; the stop-order test substitutes a
// recorder, so the order is observed rather than inferred from timing.
type taskScheduler interface {
	Run(ctx context.Context) error
	Stop(ctx context.Context) error
	Members(window string) []tasks.Kind
}

var _ taskScheduler = (*scheduler.Scheduler)(nil)

// kernelTasks is what the tasks wiring holds. The native stores exist from P4c
// whenever a store is open (they only wrap a keyspace and start nothing); the
// executor, the scheduler and the routes exist only when the start rule
// (tasksNeeded) held at P7.
type kernelTasks struct {
	ks     storage.Keyspace
	st     *taskstore.Store
	stores tasks.Stores

	// Set at P7 when the rule holds, never changed after: the goroutines
	// that read them start after the build.
	defs   []tasks.Definition
	exec   tasks.Executor // Run and Shutdown are the lifecycle; the rest is the Client
	sched  taskScheduler
	server *taskhttp.Server
	ops    *metrics.Scope
	// runWindow is the body of every core.window.<name> kind: the scheduler's
	// RunWindow, set once constructTasks built the scheduler (the scheduler's
	// Starter is the executor that registered the window kinds, so it exists
	// second). nil until then.
	runWindow atomic.Pointer[func(*tasks.RC) error]

	mu       sync.Mutex
	started  bool
	stopped  bool
	schedEnd chan struct{} // closed when the scheduler goroutine returns
}

// buildTaskStores is P4c (06 §6.5.1): the native stores over c/tasks/, built
// once the store is migrated. It starts nothing and writes nothing, except
// the runs a test seam asks for (bootseam.Seams.TaskRuns, coretest's
// WithRuns).
func (k *Kernel) buildTaskStores(ctx context.Context) error {
	if k.store == nil || k.store.db == nil {
		return nil
	}
	ks, ok := k.store.db.Keyspace(taskstore.Owner)
	if !ok {
		return fmt.Errorf("kernel: tasks: owner %s has no keyspace: append taskOwnerSpec() to storageOwners", taskstore.Owner)
	}
	k.tasks = &kernelTasks{ks: ks, st: taskstore.New(ks), stores: tasks.NativeStores(ks)}
	return k.seedTaskRuns(ctx)
}

// seedTaskRuns inserts the queued runs bootseam.Seams.TaskRuns names. It is a
// test seam (coretest.WithRuns): the runs exist before P7, so the start rule
// sees them whether or not the module that owns their kind is enabled.
func (k *Kernel) seedTaskRuns(ctx context.Context) error {
	s := bootseam.From(ctx)
	if s == nil || len(s.TaskRuns) == 0 {
		return nil
	}
	now := bootClock(ctx)()
	for _, seed := range s.TaskRuns {
		kind, err := tasks.ParseKind(seed.Kind)
		if err != nil {
			return fmt.Errorf("kernel: seed runs: %w", err)
		}
		for range seed.N {
			id, err := k.tasks.stores.Runs.NewID(ctx)
			if err != nil {
				return fmt.Errorf("kernel: seed runs: %w", err)
			}
			rec := tasks.RunRecord{
				ID: id, Kind: kind, Mode: tasks.ModeLive, State: tasks.StateQueued,
				Actor: tasks.Actor{AuthMethod: "system", System: "core"}, Trigger: tasks.TriggerManual, Created: now,
				Priority: tasks.PriorityNormal, Params: json.RawMessage(`{}`),
			}
			if err := k.commitTaskBatch(ctx, func(b *storage.Batch) error { return k.tasks.stores.Runs.Insert(ctx, b, rec) }); err != nil {
				return fmt.Errorf("kernel: seed runs: %w", err)
			}
		}
	}
	return nil
}

// commitTaskBatch stages into one fresh indexed batch over c/tasks/ and
// commits it with sync.
func (k *Kernel) commitTaskBatch(ctx context.Context, stage func(b *storage.Batch) error) (err error) {
	b := k.tasks.st.NewBatch()
	defer func() { err = errors.Join(err, b.Close()) }()
	if err := stage(b); err != nil {
		return err
	}
	return b.Commit(ctx, storage.Sync)
}

// tasksNeeded is the start rule (05-tasks 5T.4 step 1, normative): tasks start
// when any kind is registered (registered counts the definitions every enabled
// module registered; core registers none of its own until F5) or c/tasks/
// holds a run. The run test reads one key under run/, never the whole family.
// In ABO's shape, before F5, both are false: nothing of tasks is built, no
// instrument exists and no route is mounted.
func tasksNeeded(ctx context.Context, registered int, st *taskstore.Store) (bool, error) {
	if registered > 0 {
		return true, nil
	}
	for _, err := range st.Scan(ctx, taskstore.RunPrefix(), nil, 1) {
		if err != nil {
			return false, fmt.Errorf("kernel: tasks: look for stored runs: %w", err)
		}
		return true, nil
	}
	return false, nil
}

// buildTasks is P7's tasks step, after the registrations were checked
// (taskProblems): apply the start rule; when it holds, upsert the definition
// snapshots, then build the executor, the scheduler and the task routes. It
// starts none of them (Run steps (5) and (6) do) and mounts nothing: the
// routes are held by the task server until the router can carry them (see
// the PR notes; httpapi has no raw handler and no auth service yet).
func (k *Kernel) buildTasks(ctx context.Context) error {
	defs := k.taskDefinitions()
	if k.tasks == nil {
		// No store is open: a kind has nowhere to keep its runs. Failing here
		// beats a module whose tasks never run, silently (fail closed).
		for _, e := range k.entries {
			if e.enabled && len(e.rec.Tasks) > 0 {
				return fmt.Errorf("kernel: module %s registers task kinds and no store is open (core.storage.path is not set: kernel.Config.StoragePath)", e.man.ID)
			}
		}
		return nil
	}
	need, err := tasksNeeded(ctx, len(defs), k.tasks.st)
	if err != nil || !need {
		return err
	}
	if err := k.upsertDefinitions(ctx, defs); err != nil {
		return err
	}
	return k.constructTasks(ctx, defs)
}

// snapshotOf is a definition's stored snapshot, def/<kind> (5T.3.11): what a
// disabled module's runs can be described by without its code, and the View
// rule the executor applies to runs of a kind that has no live definition
// (executor.EncodeDefSnapshot says how it is encoded and read). The kind is
// the key only, never in the value, because Importer.RenameKind moves the
// snapshot as bytes (taskstore.DefKey).
func snapshotOf(d tasks.Definition) ([]byte, error) { return executor.EncodeDefSnapshot(d) }

// upsertDefinitions writes def/<kind> for each registered definition, one
// batch per registration, only when the stored snapshot differs: a boot over
// an unchanged build writes nothing, and the crash-matrix region fires around
// each write only.
func (k *Kernel) upsertDefinitions(ctx context.Context, defs []tasks.Definition) error {
	for _, d := range defs {
		val, err := snapshotOf(d)
		if err != nil {
			return fmt.Errorf("kernel: tasks: snapshot of %s: %w", d.Kind(), err)
		}
		key := taskstore.DefKey(string(d.Kind()))
		old, found, err := k.tasks.st.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("kernel: tasks: read the snapshot of %s: %w", d.Kind(), err)
		}
		if found && bytes.Equal(old, val) {
			continue
		}
		exit := bootseam.Region(ctx, labelDefUpsert)
		err = k.commitTaskBatch(ctx, func(b *storage.Batch) error { return k.tasks.st.Set(b, key, val) })
		exit()
		if err != nil {
			return fmt.Errorf("kernel: tasks: write the snapshot of %s: %w", d.Kind(), err)
		}
	}
	return nil
}

// executorManifests is every manifest as the executor reads it: whether the
// module is enabled (a disabled module's, and a module storage holds, runs are
// held, 5T.3.11), the kinds its ledger lists and the kinds its system actor
// may start besides its own (TaskStarts, SEC2-15).
func (k *Kernel) executorManifests() []executor.Manifest {
	out := make([]executor.Manifest, 0, len(k.entries))
	for _, e := range k.entries {
		out = append(out, executor.Manifest{Module: string(e.man.ID), Enabled: e.enabled,
			TaskLedger: slices.Clone(e.man.TaskLedger), TaskStarts: slices.Clone(e.man.TaskStarts)})
	}
	return out
}

// executorCatalog is the scope catalog the executor builds a module system
// actor's checker from (authz.ForSystem): core's scopes and every scope an enabled
// module declares in Manifest.Permissions. It is not k.rbacCat, which holds core's
// scopes alone: ForSystem drops a scope its catalog does not declare ("held by
// no one"), so over k.rbacCat a module's system actor, which the scheduler starts
// every scheduled kind as and Deps.Tasks acts as outside a request, would hold
// none of the module's own scopes and every start of its own kind would be refused.
// It is the catalog the identity boot's role importer checks against (earlyCatalog),
// built for any app that runs the executor.
func (k *Kernel) executorCatalog() (*rbac.Catalog, error) {
	return earlyCatalog(k.identityModules())
}

// moduleLanes are the lanes every enabled module registered, and moduleSinks
// the change journals, by module ID: the executor's Lanes and ChangeSinks.
func (k *Kernel) moduleLanes() []tasks.Lane {
	var out []tasks.Lane
	for _, e := range k.entries {
		if e.enabled {
			out = append(out, e.rec.Lanes...)
		}
	}
	return out
}

func (k *Kernel) moduleSinks() map[string]tasks.ChangeSink {
	out := make(map[string]tasks.ChangeSink)
	for _, e := range k.entries {
		if e.enabled && e.rec.ChangeSink != nil {
			out[string(e.man.ID)] = e.rec.ChangeSink
		}
	}
	return out
}

// bindModuleTasks hands each enabled module its Deps.Tasks: the executor's
// ModuleClient for that module, so a call outside a request acts as the
// module's system actor and inside one as the request's principal.
func (k *Kernel) bindModuleTasks(x tasks.Executor) error {
	for _, e := range k.entries {
		if !e.enabled || e.tasksDep == nil {
			continue
		}
		c, err := executor.ModuleClient(x, string(e.man.ID))
		if err != nil {
			return fmt.Errorf("kernel: tasks: client of module %s: %w", e.man.ID, err)
		}
		e.tasksDep.bind(c)
		if e.rowsDep != nil {
			kinds := make([]tasks.Kind, 0, len(e.rec.Tasks))
			for _, d := range e.rec.Tasks {
				kinds = append(kinds, d.Kind())
			}
			e.rowsDep.bind(k.tasks.stores.Runs, kinds)
		}
	}
	return nil
}

// bindModuleHealth is P7's Registrar.Health step: each enabled module's
// components are registered with the health registry and the module's
// Deps.Health bound to their reporters. A module that declared a component in
// an app with no registry (no store is open: the registry is built with it, P4c)
// fails the boot, as a module that registers task kinds with no store does: a
// component nothing can report would silently read as never-up.
func (k *Kernel) bindModuleHealth() error {
	for _, e := range k.entries {
		if !e.enabled || e.healthDep == nil {
			continue
		}
		if len(e.rec.Health) > 0 && k.healthReg == nil {
			return fmt.Errorf("kernel: module %s registers health components and no store is open (core.storage.path is not set: kernel.Config.StoragePath)", e.man.ID)
		}
		reporters := make(map[health.ComponentID]health.Reporter, len(e.rec.Health))
		for _, c := range e.rec.Health {
			rep, err := k.healthReg.Register(c)
			if err != nil {
				return fmt.Errorf("kernel: module %s: register health component %s: %w", e.man.ID, c.ID, err)
			}
			reporters[c.ID] = rep
		}
		e.healthDep.bind(reporters)
	}
	return nil
}

// heldKinds reports a kind of a disabled module: the scheduler does not poll
// its clock.
func heldKinds(ms []executor.Manifest) func(tasks.Kind) bool {
	held := make(map[tasks.Kind]bool)
	mods := make(map[string]bool)
	for _, m := range ms {
		if m.Enabled {
			continue
		}
		mods[m.Module] = true
		for _, k := range m.TaskLedger {
			held[k] = true
		}
	}
	return func(k tasks.Kind) bool { return held[k] || mods[k.Module()] }
}

// constructTasks builds the executor, the scheduler and the task server. The
// executor's WindowMembers closes over the scheduler's Members (the scheduler
// takes the executor as its Starter, so it is built second); Principal is the
// task routes' (taskhttp.Principal), so a Client call acts as the caller its
// context carries.
func (k *Kernel) constructTasks(ctx context.Context, defs []tasks.Definition) error {
	kt := k.tasks
	cfg, err := k.coreConfig()
	if err != nil {
		return err
	}
	ops, err := k.provider.Core("ops", executor.Attributes()...)
	if err != nil {
		return fmt.Errorf("kernel: tasks: ops metrics scope: %w", err)
	}
	manifests := k.executorManifests()
	cat, err := k.executorCatalog()
	if err != nil {
		return err
	}
	floors := k.startFloors(defs)
	x, err := executor.New(executor.Options{
		StartCoRequirements: floors,
		Config:              cfg.executorConfig(),
		Stores:              kt.stores,
		NewBatch:            kt.st.NewBatch,
		Keyspace:            &kt.ks,
		Definitions:         defs,
		Manifests:           manifests,
		Lanes:               k.moduleLanes(),
		ChangeSinks:         k.moduleSinks(),
		OnTerminal:          k.derivedOnTerminal(k.derivedBuildsByKind()),
		RunWhilePaused:      k.derivedRunWhilePaused(),
		Catalog:             cat,
		Principal:           taskhttp.Principal,
		WindowMembers: func(window string) []tasks.Kind {
			if kt.sched == nil {
				return nil
			}
			return kt.sched.Members(window)
		},
		Health:       k.healthReg,
		Metrics:      ops,
		Events:       k.taskEvents(),
		Logger:       k.coreLog("tasks"),
		Now:          bootClock(ctx),
		CommitRegion: taskRunRegion(ctx),
	})
	if err != nil {
		return fmt.Errorf("kernel: tasks: executor: %w", err)
	}
	targets := k.outboxTaskTargets()
	if probs := systemStartRuleProblems(x, defs, targets, k.stageServices()); len(probs) > 0 {
		return joined(probs)
	}
	// The set the check above just read is the set the outbox origin admits: a
	// ConsumeIntoTask handler may name any registered kind through
	// (*outbox.Tx).StartRun, so the executor takes a kind's SystemStart from the
	// outbox only for a declared target. Bound once, here, before anything can mint
	// the relay's handle (executor.OutboxRuns refuses until it is).
	if err := executor.BindOutboxTargets(x, outboxTargetKinds(targets)); err != nil {
		return fmt.Errorf("kernel: tasks: outbox targets: %w", err)
	}
	// The AI router's late stager (integrations switch, ruling R4): bound to a
	// service stager now the executor exists; the router staged nothing before.
	if err := k.bindIntegrationsStager(x); err != nil {
		return err
	}
	// Step (3a)'s boot stager: bound here, where the executor is a local, so
	// the executor never escapes startTasks as a value (internal/arch's
	// relay-after-sweep rule).
	if err := k.bindDerivedStager(x); err != nil {
		return err
	}
	// The scheduler starts through the handle that carries the schedule origin
	// (executor.ScheduleStager), the one thing that lets a scheduled kind's
	// Permissions.SystemStart apply; every other holder of the executor starts
	// with no origin.
	starter, err := executor.ScheduleStager(x)
	if err != nil {
		return fmt.Errorf("kernel: tasks: scheduler starter: %w", err)
	}
	loc, err := cfg.location()
	if err != nil {
		return err
	}
	s, err := scheduler.New(scheduler.Options{
		Stores:      kt.stores,
		Starter:     starter,
		Queue:       windowQueue(x),
		NewBatch:    kt.st.NewBatch,
		Definitions: defs,
		Config:      schedulerConfig{c: cfg},
		Poll:        cfg.schedulePoll(),
		Location:    loc,
		Held:        heldKinds(manifests),
		Metrics:     executor.Schedules(x),
		Logger:      k.coreLog("scheduler"),
		Now:         bootClock(ctx),
	})
	if err != nil {
		return fmt.Errorf("kernel: tasks: scheduler: %w", err)
	}
	srv, err := taskhttp.New(taskhttp.Deps{
		Client:      x,
		Approver:    x,
		Runs:        kt.stores.Runs,
		Counts:      executor.VisibleCounts(x),
		Definitions: defs,
		Config:      cfg.store,
		Audit:       k.audit,
		Log:         k.coreLog("taskhttp"),
		// nil (the default rule: an interactive session only) unless the app
		// declared identity, then the kernel's, which also admits a key whose
		// own scopes name the requirement.
		VerifiedMethod:      k.verifiedMethod(),
		StartCoRequirements: floors,
	})
	if err != nil {
		return fmt.Errorf("kernel: tasks: routes: %w", err)
	}
	// Only a boot with core identity serves them: without auth/rbac the router
	// refuses every non-Public route (httpapi.ErrNoAuthService).
	if k.router != nil && k.identityBootDeclared() {
		if err := mountTaskRoutes(k.router.CoreGroup(), srv); err != nil {
			return err
		}
		// /api/core/v1/backups*, whose create starts through this executor
		// (the backup switch; nothing without it).
		k.mountBackupRoutes(k.router.CoreGroup(), x)
		// /api/core/v1/updater*, whose check, apply and rollback start
		// through this executor (nothing unless registerCoreKinds built the
		// updater).
		if err := k.mountUpdaterRoutes(k.router.CoreGroup(), x); err != nil {
			return err
		}
		// The journal is a core kind's store: it exists only under the tasks
		// flip (registerCoreKinds), as Describe's route list says.
		if k.tasksFlipOn() {
			if err := k.mountLogRoutes(k.router.CoreGroup()); err != nil {
				return err
			}
		}
	}
	kt.defs, kt.exec, kt.sched, kt.server, kt.ops = defs, x, s, srv, ops
	run := s.RunWindow
	kt.runWindow.Store(&run)
	return k.bindModuleTasks(x)
}

// startTasks is Run steps (5) and (6) (06 §6.5.2): the executor's resume
// sweep, dispatcher and workers, then the scheduler's goroutine. It does
// nothing when the start rule did not hold, and nothing when it already ran.
// Everything it starts stops in stopTasks, which closeCore also calls, so a
// boot that fails after it leaves nothing running.
func (k *Kernel) startTasks(ctx context.Context) error {
	kt := k.tasks
	if kt == nil || kt.exec == nil {
		return nil
	}
	kt.mu.Lock()
	defer kt.mu.Unlock()
	if kt.started || kt.stopped {
		return nil
	}
	// The outbox gets its runs handle here, not in constructTasks: once bound,
	// the relay and the consumers start runs, and nothing may start a run before
	// the restore sweep (a P4d hook) has committed (F5-18 ordering row 35,
	// internal/arch TestRelayStartsOnlyAfterTheRestoreSweep). It binds before the
	// executor runs, so a refused bind leaves nothing started.
	if err := k.bindOutboxRuns(kt.exec); err != nil {
		return err
	}
	if err := kt.exec.Run(ctx); err != nil {
		return fmt.Errorf("kernel: tasks: start the executor: %w", err)
	}
	kt.started = true
	k.startOutboxNudger(ctx)
	kt.schedEnd = make(chan struct{})
	end := kt.schedEnd
	go func() {
		defer close(end)
		err := kt.sched.Run(ctx)
		if err == nil {
			return
		}
		// Once a stop is under way the only error Run returns is its refusal
		// to start ("Run after Stop", a stop that overtook this goroutine):
		// that is the shutdown, not a fault, so it is not an ERROR. The error
		// is not a sentinel, so it is recognised by the state, not the text;
		// before any stop, any error is a fault.
		kt.mu.Lock()
		stopped := kt.stopped
		kt.mu.Unlock()
		if stopped {
			k.coreLog("scheduler").Debug("kernel: scheduler did not run: tasks already stopped", "err", err)
			return
		}
		k.coreLog("scheduler").Error("kernel: scheduler stopped with an error", "err", err)
	}()
	return nil
}

// stopTasks is the stop order of 05-tasks 5T.4 step 4 (06 §6.5.2): the
// scheduler stops first, so it fires nothing more, then the executor drains.
// It is safe to call again, and before startTasks (the scheduler and executor
// then have nothing to stop).
func (k *Kernel) stopTasks(ctx context.Context) error {
	kt := k.tasks
	if kt == nil || kt.exec == nil {
		return nil
	}
	kt.mu.Lock()
	if kt.stopped {
		kt.mu.Unlock()
		return nil
	}
	kt.stopped = true
	end := kt.schedEnd
	kt.mu.Unlock()
	var errs []error
	errs = append(errs, k.stopOutboxNudger(ctx))
	if err := kt.sched.Stop(ctx); err != nil {
		errs = append(errs, fmt.Errorf("kernel: tasks: stop the scheduler: %w", err))
	}
	if end != nil {
		select {
		case <-end:
		case <-ctx.Done():
		}
	}
	if err := kt.exec.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("kernel: tasks: drain the executor: %w", err))
	}
	return errors.Join(errs...)
}

// startCoreServices is Run's steps (5), (6) and the audit writer of step (7),
// before the listener opens. The writer is started under a context that
// outlives Run's: Run's context ends when the process is told to stop, and a
// writer bound to it would stop then, before the listener has drained and the
// executor has finished its runs, so every record they emit afterwards would
// be dropped. Only stopAudit ends the writer. It is idempotent, as startTasks
// and startAudit are: a harness boot that started the services and a later
// App.Run must not fail on the second start.
func (k *Kernel) startCoreServices(ctx context.Context) error {
	if err := k.startTasks(ctx); err != nil {
		return err
	}
	if err := k.startJournalTap(); err != nil {
		return err
	}
	if k.audit != nil {
		return startAudit(context.WithoutCancel(ctx), k.audit)
	}
	return nil
}

// The audit writer's stop grant (05-health §5H.4, the "audit writer drain"
// row). The kernel allots the audit stop A = clamp(remaining - reserve,
// min(auditStopFloor, remaining), remaining), and the writer's context ends
// audit.StopExitWait before A (auditGrant), because Shutdown can return that
// long after its context ends. The reserve is what the steps that FOLLOW the
// writer need from the shared deadline: Bus.Close (the bus's own close_drain,
// 2 s by default) and the workers and module hooks (moduleStopShare).
//
// Steps after the writer, in Run's order, and what the reserve does not cover:
//   - Bus.Close, then the workers, then the hooks: all cut at the one shared
//     deadline, so the allotment is exactly what the audit stop takes from them.
//   - closeCore: always runs, with at least lateStopFloor. Its storage close
//     takes no deadline and sits OUTSIDE the budget (it counts against the
//     supervisor's stop timeout, 05-health §5H.4), and so does the logging
//     close after it, whose context is fixed at closeCore's entry
//     (atLeastFloor(deadline)), before the storage close runs. So the reserve
//     neither covers nor can cover them. Measured on a settled fixture they
//     cost ~30 ms; settled on a production-size store storage close is 2-3 s;
//     after a bulk write it is unbounded (Pebble waits for a running
//     compaction) and has not been measured here. That is the storage-close
//     budget's to solve, not this grant's.
const (
	// auditStopFloor is the least the audit stop is allotted whatever the
	// reserve leaves: the 3 s it always had, so a small budget (the 8 s
	// container default) does not take it away. The writer's own context ends
	// audit.StopExitWait inside it (2.25 s of drain on the 8 s budget), so the
	// whole stop, exit wait included, still fits in the 3 s.
	auditStopFloor = 3 * time.Second
	// moduleStopShare is the share of the shared deadline kept for the
	// workers and module hooks that stop after the writer. It is the 5 s
	// activity-flush cap 05-health §5H.4's "Today" column cites (HEAD's
	// server_lifecycle.go:178): a configured cap taken from HEAD, not a
	// measurement of any module's stop.
	moduleStopShare = 5 * time.Second
)

// stopReserve is the time the writer's grant leaves for the steps after it:
// the bus's close drain and the modules' share.
func stopReserve(eventsCloseDrain time.Duration) time.Duration {
	return eventsCloseDrain + moduleStopShare
}

// auditGrant is the instant the writer's context must end, with now as the
// time the audit stop starts.
//
// Clamp order. First the allotment A, as before: deadline less reserve, raised
// to now + auditStopFloor, then cut to deadline (a floor never reaches past
// the shared deadline). Then the writer's context ends before A by the exit
// wait: audit.Shutdown waits up to audit.StopExitWait for the writer after its
// context ends, and a real store's Sync commit ignores the context once
// begun, so a context that ended at A would let the stop return at
// A + StopExitWait, past the deadline when A was cut to it and into the
// reserve of the later steps otherwise. Subtracting last keeps the inequality
// (grant + exit wait <= A) the one place it is decided, and keeps the floor
// and the deadline from undoing it.
//
// What is taken is at most half of what A leaves. The exit wait is subtracted
// whole while A leaves at least twice of it (1.5 s); under that a writer given
// A minus a whole exit wait would get nothing, or a negative grant, for time
// that does exist, and the stop would still wait its exit time for a stuck
// writer. So the exit wait shrinks with A (never below a half grant, never a
// grant of zero while time remains) and only in that corner can the stop
// return after A, by less than StopExitWait. With nothing left (A at or
// before now) the grant is A itself.
func auditGrant(now, deadline time.Time, reserve time.Duration) time.Time {
	end := deadline.Add(-reserve)
	if floor := now.Add(auditStopFloor); end.Before(floor) {
		end = floor
	}
	if end.After(deadline) {
		end = deadline
	}
	return end.Add(-min(audit.StopExitWait, max(end.Sub(now), 0)/2))
}

// stopCoreServices stops what startCoreServices started, in reverse: the
// scheduler, the executor's drain, then the audit writer. The writer stops
// last because it records what the scheduler's and the executor's last
// transitions emit, and while storage is still open, since it drains into it.
// Safe to call twice.
func (k *Kernel) stopCoreServices(ctx context.Context, deadline time.Time) error {
	auditStop := func(context.Context) error { return nil }
	if k.audit != nil {
		auditStop = func(ctx context.Context) error { return stopAudit(ctx, k.audit) }
	}
	drain := defaultCloseDrain
	if k.events != nil {
		drain = k.events.closeDrain
	}
	return runCoreStops(ctx, deadline, stopReserve(drain), k.stopTasks, auditStop)
}

// runCoreStops is stopCoreServices' order and its budget: the tasks stop
// within what remains of deadline, then the audit writer within auditGrant,
// so a writer that cannot drain leaves the events, workers and hooks their
// reserve, and one that can is not cut at a fixed 3 s.
func runCoreStops(ctx context.Context, deadline time.Time, reserve time.Duration, stopTasks, stopAuditWriter func(context.Context) error) error {
	ctx = context.WithoutCancel(ctx)
	tctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	errs := []error{stopTasks(tctx)}
	actx, acancel := context.WithDeadline(ctx, auditGrant(time.Now(), deadline, reserve))
	defer acancel()
	errs = append(errs, stopAuditWriter(actx))
	return errors.Join(errs...)
}

// StartCoreServices is startCoreServices without Run's listener: coretest's
// harness calls it so the denials stage 13 emits (audit.Store.Emit, async) are
// written and a test can read them back, where a store whose writer never
// started drops its queue at Stop. Safe to call again, and before App.Run,
// whose own start of the core services is then a no-op. Stop is Close's.
func (k *Kernel) StartCoreServices(ctx context.Context) error { return k.startCoreServices(ctx) }

// TaskClient is the client over the executor, nil when the start rule did not
// hold. Release F2 only: it is coretest's seam to start and read runs as the
// context's principal; no module is ever handed it (05-tasks 5T.3.10: a
// module's Deps.Tasks is wrapped per module, F5).
func (k *Kernel) TaskClient() tasks.Client {
	if k.tasks == nil || k.tasks.exec == nil {
		return nil
	}
	return k.tasks.exec
}

// TaskRecord is one run's stored record, with the result document and error
// text the Client's read model does not carry. Release F2 only, with
// TaskClient: coretest's RunResult reads it; it applies no permission rule and
// no redaction, so it is never reachable from a request.
func (k *Kernel) TaskRecord(ctx context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	if k.tasks == nil {
		return tasks.RunRecord{}, errors.New("kernel: no task store is open")
	}
	return k.tasks.stores.Runs.Get(ctx, id)
}

// taskEvents is where the executor publishes core.task.run-changed.v1,
// core.task.log-appended.v1 and core.task.finished.v1 (05-events §5E.13,
// F5-18): the bus scoped to core, which declares the three topics
// (coreTopics). Nil when the bus is not wired: the executor then publishes
// nothing. Books' Activity Log mirror subscribes to log-appended.
func (k *Kernel) taskEvents() events.Publisher {
	if k.events == nil {
		return nil
	}
	return k.events.bus.Scope("core")
}

// windowQueue is the executor's list of runs that wait for a window, nil when x
// keeps none.
func windowQueue(x tasks.Executor) scheduler.WindowQueue {
	if q := executor.WindowRuns(x); q != nil {
		return q
	}
	return nil
}
