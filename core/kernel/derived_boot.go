// file: core/kernel/derived_boot.go
// guid: 6b0f2c8e-1d47-4a93-b5e2-8c7f4a1d9e30

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// The wiring of derived.go (F7-09 stage 3c): P7 checks the registrations
// (consumeIntegrations), the build tasks join the executor's definitions, Run
// step (3a) loads each index and starts what is owed through the kernel's boot
// stager, and a build that succeeds marks its record ready in its terminal
// batch.

// derivedStageService is the core service step (3a)'s starts are recorded as
// staged by (executor.BootStager): "service:derived:boot" on the run.
const derivedStageService = "derived"

// derivedDecls are the enabled modules' derived-index registrations, modules
// in entry order (ID order), each module's in registration order.
func (k *Kernel) derivedDecls() []derivedDecl {
	var decls []derivedDecl
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		for _, d := range e.rec.Derived {
			decls = append(decls, derivedDecl{Module: string(e.man.ID), Name: d.Name, Hooks: d.Hooks, Build: d.Build, RebuiltBy: d.RebuiltBy})
		}
	}
	return decls
}

// derivedBuildDefinitions are the build tasks the enabled modules registered
// with their derived indexes: the executor runs them like any registered
// kind (a person with the kind's Start may start one by hand), and step (3a)
// starts one when a build is owed.
func (k *Kernel) derivedBuildDefinitions(e *entry) []tasks.Definition {
	var out []tasks.Definition
	for _, d := range e.rec.Derived {
		if d.Build != nil {
			out = append(out, d.Build)
		}
	}
	return out
}

// derivedStartable is what step (3a) may start: every registered build kind,
// and core's full-text rebuild whenever core registers it (the index engine
// is built: the integrations switch), since the engine's pending rebuilds are
// queued at step (3a) for whichever module opened the index.
func (k *Kernel) derivedStartable() map[tasks.Kind]bool {
	out := map[tasks.Kind]bool{}
	if k.index != nil {
		out[bleveindex.RebuildKind] = true
	}
	for _, d := range k.derivedDecls() {
		switch {
		case d.Build != nil:
			out[d.Build.Kind()] = true
		case d.RebuiltBy != "":
			out[d.RebuiltBy] = true
		}
	}
	return out
}

// derivedRunWhilePaused is the executor's RunWhilePaused (F7-09 ruling R24),
// sorted: the build kind of every enabled module's derived index, and core's
// full-text rebuild when the index engine is built (the one case in which it
// is a registered kind; a RebuiltBy registration names that same kind, so it
// adds nothing). A derived-index build and core's full-text rebuild are system
// upkeep that readiness and search wait on, which HEAD ran outside its task
// system (memdb's warmup at open, the search backfill as a goroutine), so an
// operator pause, which is for user-facing jobs, does not hold them. The set
// comes from the registrations, never from matching a kind's name.
func (k *Kernel) derivedRunWhilePaused() []tasks.Kind {
	kinds := map[tasks.Kind]bool{}
	if k.index != nil {
		kinds[bleveindex.RebuildKind] = true
	}
	for kind := range k.derivedBuildsByKind() {
		kinds[kind] = true
	}
	return slices.Sorted(maps.Keys(kinds))
}

// derivedStage is step (3a)'s entry in stageServices: nil when no enabled
// module registers a derived index.
func (k *Kernel) derivedStage() *stageService {
	kinds := k.derivedStartable()
	if len(kinds) == 0 {
		return nil
	}
	return &stageService{name: derivedStageService, declares: func(kind tasks.Kind) bool { return kinds[kind] }}
}

// derivedOnTerminal is the executor's OnTerminal: a derived build that
// succeeded records its index ready (markDerivedBuilt), so the next boot does
// not owe the build again. The record is written as its own commit, inside the
// terminal transition (an error aborts the run's terminal commit, which the
// executor retries).
func (k *Kernel) derivedOnTerminal(builds map[tasks.Kind]derivedDecl) func(context.Context, *storage.Batch, tasks.RunView) error {
	if len(builds) == 0 {
		return nil
	}
	return func(ctx context.Context, _ *storage.Batch, v tasks.RunView) error {
		d, ok := builds[v.Kind]
		if !ok || v.State != tasks.StateSucceeded || k.store == nil || k.store.db == nil {
			return nil
		}
		return markDerivedBuilt(ctx, k.store.db, d.Module, d.Name, nil)
	}
}

// derivedBuildsByKind maps each registered build kind to its registration.
func (k *Kernel) derivedBuildsByKind() map[tasks.Kind]derivedDecl {
	out := map[tasks.Kind]derivedDecl{}
	for _, d := range k.derivedDecls() {
		if d.Build != nil {
			out[d.Build.Kind()] = d
		}
	}
	return out
}

// bindDerivedStager binds step (3a)'s boot stager (executor.BootStager)
// over the executor right after constructTasks built it, so the executor
// never leaves startTasks as a value; runDerivedStep starts through it.
func (k *Kernel) bindDerivedStager(x tasks.Executor) error {
	if len(k.derivedDecls()) == 0 && k.index == nil {
		return nil
	}
	st := k.derivedStage()
	if st == nil {
		return nil
	}
	stager, err := executor.BootStager(x, st.name, st.declares)
	if err != nil {
		return fmt.Errorf("kernel: derived indexes: the boot stager: %w", err)
	}
	k.derivedStager = stager
	return nil
}

// runDerivedStep is Run step (3a) for the derived indexes, after module hooks
// and workers started and before the bus opens: runDerived over the
// registrations, with this boot's restore bit, starting each owed build
// through the boot stager (the run is queued; the executor dispatches it at
// step 5); then one core rebuild for every full-text index the engine lists as
// pending (new, recreated for a mapping change, interrupted, or degraded).
// Nothing here fails the boot: a record or start that fails leaves the record
// owing the build, so the next boot queues it, and is logged at ERROR.
func (k *Kernel) runDerivedStep(ctx context.Context) {
	decls := k.derivedDecls()
	if (len(decls) == 0 && k.index == nil) || k.store == nil || k.store.db == nil {
		return
	}
	// The Loads run here, outside every module hook, so a module's own
	// start extension does not reach the service manager (extendStart): ask
	// for their time once, as the kernel's own step. A Load may read an
	// artifact that scales with the library (books' HNSW snapshot).
	k.sendExtend(coreOwner, kernelStepPrefix+"run derived indexes")
	log := k.coreLog("derived")
	kt := k.tasks
	stager := k.derivedStager
	if kt == nil || kt.st == nil || stager == nil {
		log.ErrorContext(ctx, "kernel: derived indexes are registered but the task executor was not built; no build is started")
		return
	}
	db := k.store.db
	start := func(ctx context.Context, kind tasks.Kind, params json.RawMessage) (err error) {
		b := kt.st.NewBatch()
		defer func() { err = errors.Join(err, b.Close()) }()
		if _, err = stager.StartIn(ctx, b, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: params, Trigger: tasks.TriggerOnStart}); err != nil {
			return err
		}
		return b.Commit(ctx, storage.Sync)
	}
	restored := k.swap != nil && k.swap.out.Boot == restoreswap.BootRestore
	blocking, err := runDerived(ctx, db, storage.DerivedRoot(k.cfg.StoragePath), decls, restored,
		func(ctx context.Context, kind tasks.Kind) error { return start(ctx, kind, nil) }, nil, derivedLog(log))
	if err != nil {
		log.ErrorContext(ctx, "kernel: step (3a) did not finish the derived indexes; the next boot rebuilds what is left", "err", err)
	}
	if len(blocking) > 0 {
		log.InfoContext(ctx, "kernel: blocking derived indexes are rebuilding", "indexes", blocking)
	}
	if k.index == nil {
		return
	}
	for _, ref := range k.index.PendingRebuilds() {
		params, err := json.Marshal(bleveindex.RebuildParams{Module: ref.Module, Index: ref.Index})
		if err == nil {
			err = start(ctx, bleveindex.RebuildKind, params)
		}
		if err != nil {
			log.ErrorContext(ctx, "kernel: the full-text index needs a rebuild that could not be queued", "module", ref.Module, "index", ref.Index, "err", err)
			continue
		}
		log.InfoContext(ctx, "kernel: full-text index rebuild queued", "module", ref.Module, "index", ref.Index)
	}
}
