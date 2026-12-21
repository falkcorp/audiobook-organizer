// file: core/kernel/start_corequirements.go
// guid: 7a3f1c92-5e48-4b6d-a0c1-2d9e8f4b7a63

package kernel

import (
	"fmt"
	"slices"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/logjournal"
	"github.com/falkcorp/mediacore/internal/storagetasks"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/updater"
)

// CoreTaskKinds names every kind registerCoreKinds can register (window kinds
// aside, which take core's built-in exemption): the F5-03 kinds and the three
// late-owner kinds (the two interim ones, each registered only when its
// backend is supplied, and core.diagnostics.export and core.diagnostics.prune,
// registered with the identity boot), core backup's, the events flip's
// outbox relay (eventsTaskDefinitions), and the updater's three (registered
// when the app ships an updater, F8-04b).
// An app's start co-requirement table may name any of them whether or not this
// boot registers it, so a table written for the tasks flip passes P7 with the
// flip off, with an interim backend absent, and under Describe (which does not
// run registerCoreKinds). When core registers a new kind of its own, it is
// added here and every app that boots tasks adds its row in the same change.
func CoreTaskKinds() []tasks.Kind {
	return []tasks.Kind{
		storagetasks.KindCompact,
		storagetasks.KindCensus,
		executor.KindPrune,
		logjournal.KindPrune,
		providerhttp.ReleaseHoldsKind,
		ai.BatchPollKind,
		diagnostics.ExportKind,
		diagnostics.PruneKind,
		backup.KindCreate,
		backup.KindVerify,
		backup.KindPrune,
		backup.KindStageRestore,
		backup.KindStageRestoreFromPoint,
		outbox.RelayKind,
		integrationsHealthKind,
		library.TransferRecoverKind,
		bleveindex.RebuildKind,
		updater.KindCheck,
		updater.KindApply,
		updater.KindRollback,
	}
}

// startCoRequirementProblems is P7's check of Config.TaskStartCoRequirements
// (design task-start-app-corequirement 3.4, rows 1-11): every row names a known
// kind (registered, in any manifest's TaskLedger enabled or not, in a disabled
// module's namespace, or one of CoreTaskKinds) that is not a window kind, once, with exactly one of Need and
// None; a Need is AllOf over app scopes the executor catalog declares, none
// Sensitive or Confining (any manifest's declaration, enabled or not); a floored kind declares no Schedule; and every
// registered kind has a row. Completeness is always armed: a nil table is an
// empty one. Pure, so Describe runs it too.
func (k *Kernel) startCoRequirementProblems() []module.Problem {
	defs := k.taskDefinitions()
	rows := k.cfg.TaskStartCoRequirements
	if len(defs) == 0 && len(rows) == 0 {
		return nil
	}
	known := make(map[tasks.Kind]bool)
	for _, kind := range CoreTaskKinds() {
		known[kind] = true
	}
	// A disabled module's kinds and scopes stay reserved (06 §6.5.1 P1), so
	// the app's one table serves every boot: a row of a disabled module's kind
	// is known by its namespace, and a floor naming a disabled module's scope
	// is judged against that manifest's declaration. At run time such a floor
	// is held by no one (fail closed); the kind itself is not registered.
	dormant := make(map[string]bool)
	mods := make([]identityModule, 0, len(k.entries))
	for _, e := range k.entries {
		for _, kind := range e.man.TaskLedger {
			known[kind] = true
		}
		if !e.enabled {
			dormant[string(e.man.ID)] = true
		}
		mods = append(mods, identityModule{
			ID:              string(e.man.ID),
			Permissions:     e.man.Permissions,
			Roles:           e.man.Roles,
			ImportedRoleIDs: e.man.ImportedRoleIDs,
		})
	}
	registered := make([]tasks.Kind, 0, len(defs))
	scheduled := make(map[tasks.Kind]bool)
	for _, d := range defs {
		known[d.Kind()] = true
		registered = append(registered, d.Kind())
		if tasks.CommonOf(d).Schedule != nil {
			scheduled[d.Kind()] = true
		}
	}
	var cat *rbac.Catalog
	var probs []module.Problem
	if c, err := earlyCatalog(mods); err != nil {
		probs = append(probs, module.Problem{Kind: module.ProblemStartCoRequirement,
			Detail: fmt.Sprintf("task start co-requirements: the scope catalog does not build: %v", err)})
	} else {
		cat = c
	}
	for _, err := range tasks.CheckStartCoRequirements(rows,
		func(kind tasks.Kind) bool { return known[kind] || dormant[kind.Module()] }, registered,
		func(kind tasks.Kind) bool { return scheduled[kind] }, cat) {
		probs = append(probs, module.NewProblem("", module.ProblemStartCoRequirement, err))
	}
	return probs
}

// startFloors is the validated table as the executor and the task routes take
// it: the floor rows of registered kinds only, by kind. P7 has already refused a
// malformed table, so this only filters.
func (k *Kernel) startFloors(defs []tasks.Definition) map[tasks.Kind]rbac.Requirement {
	out := make(map[tasks.Kind]rbac.Requirement)
	for _, r := range k.cfg.TaskStartCoRequirements {
		if r.Need.IsZero() {
			continue
		}
		if slices.ContainsFunc(defs, func(d tasks.Definition) bool { return d.Kind() == r.Kind }) {
			out[r.Kind] = r.Need
		}
	}
	return out
}
