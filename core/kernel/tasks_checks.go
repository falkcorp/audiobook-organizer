// file: core/kernel/tasks_checks.go
// guid: 8d3a6f17-2c94-4b5e-a1d0-7f6e9c2b5a38

package kernel

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/internal/scheduler"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// ledgerProblems is P1's static task check of every manifest, enabled or not
// (06 §6.5.1 P1; 05-tasks 5T.3.11): each TaskLedger entry parses as a
// tasks.Kind whose module segment is the manifest's own ID, and no kind is
// listed twice, within a manifest or across two. A disabled module's ledger
// is read while it is off (its stored runs are held, not unknown), so a
// malformed or foreign entry would let it claim another module's runs.
func ledgerProblems(entries []*entry) []module.Problem {
	var probs []module.Problem
	owner := make(map[tasks.Kind]module.ID)
	for _, e := range entries {
		id := e.man.ID
		for _, raw := range e.man.TaskLedger {
			k, err := tasks.ParseKind(string(raw))
			if err != nil {
				probs = append(probs, module.NewProblem(id, module.ProblemTaskKindNamespace, fmt.Errorf("TaskLedger entry %q: %w", raw, err)))
				continue
			}
			if k.Module() != string(id) {
				probs = append(probs, module.Problem{Module: id, Kind: module.ProblemTaskKindNamespace,
					Detail: fmt.Sprintf("TaskLedger entry %q is not in module %s's namespace (%s.<name>)", k, id, id)})
				continue
			}
			if first, dup := owner[k]; dup {
				probs = append(probs, module.Problem{Module: id, Kind: module.ProblemDuplicateTaskKind,
					Detail: fmt.Sprintf("TaskLedger entry %q is already listed by module %s", k, first)})
				continue
			}
			owner[k] = id
		}
	}
	return probs
}

// dataMigrationProblems is P1's ownership check of Manifest.DataMigrations
// and of the steps Manifest.Cutover returns for imp (06 §6.4.2): a module
// migrates its own owner's rows only, so a migration whose Owner is not
// storage.Owner(<the module's ID>) is a ProblemMigrationOrder. Their ordering
// and the rest of 05-storage 5S.3.6's registration rules are NewDataMigrations'
// (it lists every problem, once, when the store opens).
func dataMigrationProblems(entries []*entry, imp *lateImporters) []module.Problem {
	var probs []module.Problem
	for _, e := range entries {
		for _, m := range manifestMigrations(e.man, imp) {
			if m.Owner != storage.Owner(e.man.ID) {
				probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemMigrationOrder,
					Detail: fmt.Sprintf("data migration %q names owner %q; a module's data migrations are its own owner's (%q)", m.ID, m.Owner, storage.Owner(e.man.ID))})
			}
		}
	}
	return probs
}

// manifestMigrations is every migration a manifest declares: its
// DataMigrations, then the steps its Cutover func returns for the importers
// scoped to its module (imp.valuesFor), in declaration order (06 §6.4.2). It
// takes the lateImporters, not a built module.Importers, so a call site cannot
// give a manifest the importers of another module.
func manifestMigrations(man module.Manifest, imp *lateImporters) []datamigrate.DataMigration {
	migs := slices.Clone(man.DataMigrations)
	if man.Cutover != nil {
		migs = append(migs, man.Cutover(imp.valuesFor(man.ID))...)
	}
	return migs
}

// taskDefinitions are the definitions every enabled module registered, in
// module ID order and registration order.
func (k *Kernel) taskDefinitions() []tasks.Definition {
	var defs []tasks.Definition
	for _, e := range k.taskEntries() {
		if e.enabled {
			defs = append(defs, e.rec.Tasks...)
			defs = append(defs, k.derivedBuildDefinitions(e)...)
		}
	}
	return defs
}

// taskProblems is P7's check of every enabled module's Registrar.Tasks and
// Registrar.Resources records (06 §6.5.1 P7; 05-tasks 5T.3.1, 5T.3.8). It is
// pure, so Describe runs it too. Each registered definition must:
//
//   - carry no constructor problem (tasks.Problems);
//   - name a kind in its registering module's namespace, and in the module's
//     TaskLedger (ProblemTaskKindNamespace, ProblemTaskLedger), once;
//   - not claim tasks.PrioritySystem, which only core's own kinds may;
//   - start under a permission of the module's own namespace or core's
//     (ProblemPermissionNamespace; the 05-rbac R3 rule);
//   - name, in its Effects, only resource kinds its module declared through
//     Registrar.Resources, and write only its own module's resources.
//
// scheduler.ValidateSchedules then judges every schedule over the declared
// keys. Every problem is reported, none stops the others.
//
// What 06 §6.4.2 leaves to the kernel and F2 cannot fully check: that a
// view-class scope is not what Perms.Start asks for holds for core's scopes
// only (a module's PermissionSpec.Class arrives with Manifest.Permissions,
// F4), and a module kind's schedule config key is declared only when the
// config boot is on and the module's Manifest.Settings section holds it (with
// the boot off no module section is registered, so every such key is refused).
func (k *Kernel) taskProblems() []module.Problem {
	var probs []module.Problem
	// SEC-9 reads the live catalog: core's scopes and every enabled module's
	// declared permissions (earlyCatalog, the catalog the role importer and the
	// executor's system actors use), not core's alone. A catalog that does not
	// build is reported once and SEC-9 is skipped: its scopes are what is wrong.
	viewer, err := newViewerView(k.identityModules())
	if err != nil {
		probs = append(probs, module.NewProblem("", module.ProblemInvalidRegistration, err))
	}
	for _, e := range k.taskEntries() {
		if !e.enabled {
			continue
		}
		probs = append(probs, k.moduleTaskProblems(e, viewer)...)
	}
	probs = append(probs, k.laneProblems()...)
	probs = append(probs, k.taskStartProblems()...)
	probs = append(probs, k.startCoRequirementProblems()...)
	// The ConsumeIntoTask targets are complete only once the outbox froze, which
	// is later in P7 (identityConsume): an app with an outbox runs the
	// declaration check there, and a read here would see no consumer and refuse
	// every flagged consumer target as an unused grant. An app with none has a
	// final, empty set, so the check runs here for it, Describe included.
	if k.flip() == nil {
		probs = append(probs, systemStartDeclProblems(k.taskDefinitions(), k.outboxTaskTargets(), k.stageServices())...)
	}
	// ValidateSchedules judges the registered definitions' schedules over the
	// declared keys, so with no definition there is nothing to judge and the
	// config store is not built (Kernel.coreConfig). With one, a module kind's
	// schedule key is declared by its module's section when the config boot
	// registered it, else refused: declared knows core's keys only.
	if defs := k.taskDefinitions(); len(defs) > 0 {
		cfg, err := k.coreConfig()
		if err != nil {
			return append(probs, module.NewProblem("", module.ProblemInvalidRegistration, err))
		}
		if err := scheduler.ValidateSchedules(defs, cfg.declared); err != nil {
			probs = append(probs, module.NewProblem("", module.ProblemInvalidRegistration, err))
		}
	}
	return probs
}

// moduleTaskProblems is taskProblems for one module. viewer is SEC-9's view of
// the live catalog, nil when that catalog did not build.
func (k *Kernel) moduleTaskProblems(e *entry, viewer *viewerView) []module.Problem {
	id := e.man.ID
	var probs []module.Problem
	bad := func(kind module.ProblemKind, format string, args ...any) {
		probs = append(probs, module.Problem{Module: id, Kind: kind, Detail: fmt.Sprintf(format, args...)})
	}
	resources := e.rec.Resources
	seen := make(map[tasks.Kind]bool)
	// A derived index's build task (Registrar.DerivedIndex) is a task of its
	// module like any other: the same rules, the same TaskLedger.
	for _, d := range append(slices.Clone(e.rec.Tasks), k.derivedBuildDefinitions(e)...) {
		if d == nil {
			bad(module.ProblemInvalidRegistration, "Registrar.Tasks was given a nil definition")
			continue
		}
		kind := d.Kind()
		for _, err := range tasks.Problems(d) {
			probs = append(probs, module.NewProblem(id, module.ProblemInvalidRegistration, fmt.Errorf("task %s: %w", kind, err)))
		}
		switch {
		case kind.Module() != string(id):
			bad(module.ProblemTaskKindNamespace, "task kind %q is not in module %s's namespace (%s.<name>)", kind, id, id)
		case !slices.Contains(e.man.TaskLedger, kind):
			bad(module.ProblemTaskLedger, "task kind %q is registered but not listed in Manifest.TaskLedger", kind)
		}
		if seen[kind] {
			bad(module.ProblemDuplicateTaskKind, "task kind %q is registered twice", kind)
		}
		seen[kind] = true
		c := tasks.CommonOf(d)
		if c.Priority == tasks.PrioritySystem && id != coreModuleID {
			bad(module.ProblemInvalidRegistration, "task kind %q asks for PrioritySystem, which only core's own kinds may", kind)
		}
		if c.Background && id != coreModuleID {
			bad(module.ProblemInvalidRegistration, "task kind %q is marked Background, which only core's own kinds may be", kind)
		}
		for _, p := range c.Perms.Start.Permissions() {
			if ns, _, _ := strings.Cut(string(p), ":"); ns != string(id) && ns != "core" {
				bad(module.ProblemPermissionNamespace, "task kind %q starts under %q, outside module %s's namespace and core's", kind, p, id)
			}
		}
		// A RouteStarts arm replaces Start for a start made through it, so its Req
		// is held to Start's namespace rule and to SEC-9 below.
		for _, name := range slices.Sorted(maps.Keys(c.Perms.RouteStarts)) {
			arm := c.Perms.RouteStarts[name]
			for _, p := range arm.Req.Permissions() {
				if ns, _, _ := strings.Cut(string(p), ":"); ns != string(id) && ns != "core" {
					bad(module.ProblemPermissionNamespace, "task kind %q route arm %q starts under %q, outside module %s's namespace and core's", kind, name, p, id)
				}
			}
			if c.Perms.StartableByViewers == "" && viewer != nil {
				scopes, open := viewer.startScopes(arm.Req)
				for _, p := range scopes {
					bad(module.ProblemInvalidRegistration, "task kind %q route arm %q starts under the view-class scope %q (Permissions.StartableByViewers is empty, SEC-9)", kind, name, p)
				}
				if open {
					bad(module.ProblemInvalidRegistration, "task kind %q route arm %q starts under %s, which every signed-in viewer satisfies (Permissions.StartableByViewers is empty, SEC-9)", kind, name, arm.Req)
				}
			}
		}
		// SEC-9: a Start that a viewer alone satisfies is refused unless the
		// definition gives a reviewed reason. It is judged over the live catalog,
		// so a module's own view scopes, a scope the viewer seed holds (core:self),
		// a scope no module declared and everything a held scope implies all count.
		if c.Perms.StartableByViewers == "" && viewer != nil {
			scopes, open := viewer.startScopes(c.Perms.Start)
			for _, p := range scopes {
				bad(module.ProblemInvalidRegistration, "task kind %q starts under the view-class scope %q (Permissions.StartableByViewers is empty, SEC-9)", kind, p)
			}
			if open {
				bad(module.ProblemInvalidRegistration, "task kind %q starts under %s, which every signed-in viewer satisfies (Permissions.StartableByViewers is empty, SEC-9)", kind, c.Perms.Start)
			}
		}
		// Manage is checked in the same namespaces as Start (its own scopes or
		// core's); it is not a start, so the view-class rule above does not apply
		// (a settings.manage equivalent may hold a view scope such as
		// core:system.view among its AllOf).
		for _, p := range c.Perms.Manage.Permissions() {
			if ns, _, _ := strings.Cut(string(p), ":"); ns != string(id) && ns != "core" {
				bad(module.ProblemPermissionNamespace, "task kind %q is managed under %q, outside module %s's namespace and core's", kind, p, id)
			}
		}
		// Manage is checked in the same namespaces as Start (its own scopes or
		// core's); it is not a start, so the view-class rule above does not apply
		// (a settings.manage equivalent may hold a view scope such as
		// core:system.view among its AllOf).
		for _, p := range c.Perms.Manage.Permissions() {
			if ns, _, _ := strings.Cut(string(p), ":"); ns != string(id) && ns != "core" {
				bad(module.ProblemPermissionNamespace, "task kind %q is managed under %q, outside module %s's namespace and core's", kind, p, id)
			}
		}
		for _, r := range c.Effects.ReadSet() {
			if r.Module == string(id) && !slices.Contains(resources, r.Kind) {
				bad(module.ProblemInvalidRegistration, "task kind %q reads resource kind %q, which module %s did not declare with Registrar.Resources", kind, r.Kind, id)
			}
		}
		for _, r := range c.Effects.WriteSet() {
			switch {
			case r.Module != string(id):
				bad(module.ProblemInvalidRegistration, "task kind %q writes %s/%s, another module's resource", kind, r.Module, r.Kind)
			case !slices.Contains(resources, r.Kind):
				bad(module.ProblemInvalidRegistration, "task kind %q writes resource kind %q, which module %s did not declare with Registrar.Resources", kind, r.Kind, id)
			}
		}
	}
	return probs
}

// viewerView is SEC-9's model of a viewer: the scopes a principal holds when it
// holds only what a viewer can hold, over one catalog.
type viewerView struct {
	cat  *rbac.Catalog
	held map[rbac.Permission]bool
}

// newViewerView builds the view over the live catalog of mods (earlyCatalog:
// core's scopes and every declared permission). A viewer holds every view-class
// scope, every scope a seed viewer is granted by default (core:self is
// action-class and the built-in viewer role holds it; a module may grant its own
// scope to the viewer role the same way), and everything those scopes imply,
// transitively: an implied scope is held, so a requirement for it is satisfied.
// The class, the grants and the implications are the catalog's, not a list kept
// here.
func newViewerView(mods []identityModule) (*viewerView, error) {
	cat, err := earlyCatalog(mods)
	if err != nil {
		return nil, err
	}
	v := &viewerView{cat: cat, held: map[rbac.Permission]bool{}}
	var add func(p rbac.Permission)
	add = func(p rbac.Permission) {
		if v.held[p] {
			return
		}
		v.held[p] = true
		if spec, ok := cat.Lookup(p); ok {
			for _, implied := range spec.Implies {
				add(implied)
			}
		}
	}
	for spec := range cat.All() {
		if spec.Class == rbac.ClassView || slices.Contains(spec.DefaultGrants, rbac.RoleViewer) {
			add(spec.Name)
		}
	}
	return v, nil
}

// holds is the question SEC-9 asks of one scope: could a principal that holds
// only what a viewer can hold have it? A scope the catalog does not hold fails
// closed (true): its class is not known, so it may be a viewer's.
func (v *viewerView) holds(p rbac.Permission) bool {
	if _, ok := v.cat.Lookup(p); !ok {
		return true
	}
	return v.held[p]
}

// satisfies reports whether a principal holding every scope holds accepts and no
// other satisfies req: an AllOf needs every one of its scopes held, an AnyOf one
// of them, and Public and AnyAuthenticated need nothing a viewer lacks.
// Delegated, the legacy kinds and the zero Requirement are not scope checks and
// are false here, as they are for core's checker.
func (v *viewerView) satisfies(req rbac.Requirement) bool {
	switch req.Kind() {
	case rbac.KindPublic, rbac.KindAuthenticated:
		return true
	case rbac.KindAllOf:
		ps := req.Permissions()
		return len(ps) > 0 && !slices.ContainsFunc(ps, func(p rbac.Permission) bool { return !v.holds(p) })
	case rbac.KindAnyOf:
		return slices.ContainsFunc(req.Permissions(), v.holds)
	}
	return false
}

// startScopes is SEC-9's finding for one Start requirement: nothing when a
// viewer alone cannot satisfy it (such as the AllOf of core:system.view and an
// action-class scope the settings atoms list: the view scope in it widens
// nothing). When one can, the view-class scopes of req that let it, and open
// when no view-class scope is the reason: Public and AnyAuthenticated name no
// scope, core:self and any other scope the viewer seed holds are action-class,
// and a scope no module declared or that a held scope implies has no class that
// says so. The kind is refused either way.
func (v *viewerView) startScopes(req rbac.Requirement) (scopes []rbac.Permission, open bool) {
	if !v.satisfies(req) {
		return nil, false
	}
	switch req.Kind() {
	case rbac.KindPublic, rbac.KindAuthenticated:
		return nil, true
	}
	for _, p := range req.Permissions() {
		if spec, ok := v.cat.Lookup(p); ok && spec.Class == rbac.ClassView {
			scopes = append(scopes, p)
		}
	}
	return scopes, len(scopes) == 0
}

// laneProblems is P7's check of Registrar.Lanes (05-tasks 5T.3.9): a lane is
// named in its registering module's namespace, <module>.<name>, like a kind
// (the same rule Common.Lanes entries follow), and every lane a registered
// definition lists in Common.Lanes is declared by some enabled module. A kind
// that names a lane nobody declared would otherwise fail at its first lease,
// ErrLaneNotDeclared, at run time and in the middle of a run.
func (k *Kernel) laneProblems() []module.Problem {
	var probs []module.Problem
	declared := make(map[tasks.LaneID]bool)
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		id := e.man.ID
		for _, l := range e.rec.Lanes {
			kind, err := tasks.ParseKind(string(l.ID))
			switch {
			case err != nil:
				probs = append(probs, module.NewProblem(id, module.ProblemInvalidRegistration, fmt.Errorf("lane %q: %w", l.ID, err)))
			case kind.Module() != string(id):
				probs = append(probs, module.Problem{Module: id, Kind: module.ProblemInvalidRegistration,
					Detail: fmt.Sprintf("lane %q is not in module %s's namespace (%s.<name>)", l.ID, id, id)})
			default:
				declared[l.ID] = true
			}
		}
	}
	for _, d := range k.taskDefinitions() {
		for _, l := range tasks.CommonOf(d).Lanes {
			if !declared[l] {
				probs = append(probs, module.Problem{Module: module.ID(d.Kind().Module()), Kind: module.ProblemInvalidRegistration,
					Detail: fmt.Sprintf("task kind %q lists lane %q, which no enabled module declared with Registrar.Lanes", d.Kind(), l)})
			}
		}
	}
	return probs
}

// taskStartProblems is P7's check of Manifest.TaskStarts (SEC2-15, COR3-10),
// pure and by name: each entry parses as a kind and is known, that is
// registered by an enabled module (or core) or listed in some manifest's
// TaskLedger, enabled or not. The kind of a DISABLED module is known through
// its ledger, so the app boots and the start is refused at run time as held
// (tasks.ErrHeld), as the manifest's doc promises; a kind no manifest or
// registration names is ProblemTaskStartUnknown. Every manifest is checked,
// enabled or not: a disabled module's manifest stays known.
func (k *Kernel) taskStartProblems() []module.Problem {
	known := make(map[tasks.Kind]bool)
	for _, e := range k.entries {
		for _, kind := range e.man.TaskLedger {
			known[kind] = true
		}
	}
	startsUnder := make(map[tasks.Kind][]rbac.Permission)
	for _, d := range k.taskDefinitions() {
		known[d.Kind()] = true
		startsUnder[d.Kind()] = tasks.CommonOf(d).Perms.Start.Permissions()
	}
	var probs []module.Problem
	for _, e := range k.entries {
		for _, raw := range e.man.TaskStarts {
			kind, err := tasks.ParseKind(string(raw))
			switch {
			case err != nil:
				probs = append(probs, module.NewProblem(e.man.ID, module.ProblemTaskStartUnknown, fmt.Errorf("TaskStarts entry %q: %w", raw, err)))
			case !known[kind]:
				probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemTaskStartUnknown,
					Detail: fmt.Sprintf("TaskStarts entry %q is neither registered nor listed in any manifest's TaskLedger", kind)})
			}
			if err != nil {
				continue
			}
			// Rejecting every core:* scope is deliberate and fails closed: no
			// manifest lists a core kind in TaskStarts today. When a real need for
			// a non-management core kind appears, loosen this to an explicit
			// allowlist of (kind, scope) pairs, after review, not to a prefix test.
			//
			// A module's system actor holds the union of its listed kinds'
			// Perms.Start. A kind that starts under a core:* scope (core:tasks.manage,
			// core:tasks.view, core:admin or any other of core's) would hand the
			// module that scope, so it may not be listed: the module's own
			// kinds, or a foreign module's kind under that module's own scope, are
			// what a TaskStarts list is for.
			for _, p := range startsUnder[kind] {
				if ns, _, _ := strings.Cut(string(p), ":"); ns == "core" {
					probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemTaskStartUnknown,
						Detail: fmt.Sprintf("TaskStarts entry %q starts under %q, a core scope a module's system actor never holds", kind, p)})
					break
				}
			}
		}
	}
	return probs
}
