// file: core/internal/executor/start.go
// guid: 89eb5ff3-93fb-4a22-9970-d55b28fbbe40

package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/authz"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// systemMethod is the AuthMethod of a module system actor (SEC2-15).
const systemMethod = "system"

// tokenMethod is the AuthMethod of an API key (tasks.Actor's vocabulary).
const tokenMethod = "token"

// starter is who makes a start: the caller's checker (nil: none) and, for
// rc.Enqueue, the definition of the run whose body makes it (permitStart).
type starter struct {
	who    rbac.Checker
	parent *def
	// origin is set by a minted handle alone (origin.go), never from a request:
	// it is what lets a kind's Perms.SystemStart apply (admitsSystemStart).
	origin startOrigin
	// parentOrigin and parentRun are the recorded origin and the ID of the run
	// whose body makes an rc.Enqueue (parent is that run's definition).
	parentOrigin string
	parentRun    tasks.RunID
	// parentInfo is the run context rc.Enqueue was made from (runOf of the
	// attempt's context, set only by startAttempt): its childrenChecked is what the
	// person who started that run tree was checked for (childReach).
	parentInfo runInfo
}

// startMode is how a start resolves an unset mode.
type startMode uint8

const (
	modeDefault  startMode = iota // HTTP route / Client.Start: rule 2 (Preview for writers, Live for ReadOnly)
	modeRequired                  // StartIn: ErrModeUnset
	modeApprove                   // Approve's apply run: Live, and the one start that may name a plan
)

// Start implements tasks.Client.Start: the caller is stamped from ctx
// (Options.Principal) and the rule-2 mode default applies (5T.3.7).
func (e *executor) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	who, err := e.stamp(ctx, &req)
	if err != nil {
		return tasks.RunRef{}, err
	}
	st := starter{who: who}
	if req.Route != "" {
		if st.origin, err = routeOrigin(ctx, kind, &req, who); err != nil {
			return tasks.RunRef{}, err
		}
	}
	return e.startAs(ctx, kind, req, st)
}

// routeOrigin is the origin of a Client.Start that names a Perms.RouteStarts arm
// (StartRequest.Route; F5-18 RouteStarts). The executor mints it only for a
// call through a ModuleClient of the kind's own module (the module's own route
// serves it) that carries a request principal: that person's start is then
// judged on the arm's Req (permitStart) and skips the floor (permitFloor step
// 2). The module's own system actor (a ModuleClient call outside a request)
// has no route to stand for: the arm is dropped and the start judged as
// without it, which widens nothing. Any other caller naming an arm is refused.
func routeOrigin(ctx context.Context, kind tasks.Kind, req *tasks.StartRequest, who rbac.Checker) (startOrigin, error) {
	if m, _ := ctx.Value(moduleKey{}).(string); m == "" || m != kind.Module() {
		return startOrigin{}, fmt.Errorf("%w: start %s: route arm %q named outside module %s's own client", tasks.ErrNotPermitted, kind, req.Route, kind.Module())
	}
	if _, system := who.(moduleChecker); system {
		req.Route = ""
		return startOrigin{}, nil
	}
	if who == nil {
		return startOrigin{}, fmt.Errorf("%w: start %s: route arm %q with no caller identity", tasks.ErrNotPermitted, kind, req.Route)
	}
	return startOrigin{kind: originRoute, route: req.Route}, nil
}

// startAs is Start for a caller already resolved into s: the one body of Client.Start
// and of the relay's nudge (runsHandle.Start), which differ only in who stamps s.
func (e *executor) startAs(ctx context.Context, kind tasks.Kind, req tasks.StartRequest, s starter) (tasks.RunRef, error) {
	var (
		ref tasks.RunRef
		err error
	)
	err = e.startLocked(ctx, kind, req, s, modeDefault, func(prep prepared) error {
		return e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
			var err error
			ref, err = e.stageStart(ctx, b, prep)
			return err
		})
	})
	if err != nil {
		return tasks.RunRef{}, err
	}
	e.wakeDispatcher()
	return ref, nil
}

// StartIn implements tasks.Stager/Executor.StartIn: the run is staged into
// the caller's b (inside the caller's WriteRuns), the actor is the system
// actor of the module that owns kind, and Mode must be set (5T.3.10,
// 5T.3.12; COR2-5).
func (e *executor) StartIn(ctx context.Context, b *storage.Batch, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	return e.startIn(ctx, b, kind, req, startOrigin{})
}

// startIn is StartIn for o, the origin a minted handle stamps (origin.go); the
// plain StartIn passes none, so its start is judged on Perms.Start alone.
func (e *executor) startIn(ctx context.Context, b *storage.Batch, kind tasks.Kind, req tasks.StartRequest, o startOrigin) (tasks.RunRef, error) {
	if b == nil {
		return tasks.RunRef{}, errors.New("executor: StartIn needs a batch")
	}
	req.Actor = tasks.Actor{AuthMethod: systemMethod, System: kind.Module()}
	req.IdempotencyKey = "" // the relay's same-batch cursor commit is its guarantee (SIMP3-8)
	prep, err := e.prepare(ctx, kind, req, starter{origin: o}, modeRequired)
	if err != nil {
		return tasks.RunRef{}, err
	}
	prep.batchFold = true
	ref, err := e.stageStart(ctx, b, prep)
	if err == nil {
		e.wakeDispatcher()
	}
	return ref, err
}

// startLocked prepares and runs commit under startMu: every start but a
// plan's apply run may fold into an existing run (stageFold), and the
// dedupe read and the insert must not interleave in this process (the
// store's own guard keys cover the commit).
func (e *executor) startLocked(ctx context.Context, kind tasks.Kind, req tasks.StartRequest, s starter, m startMode, commit func(prepared) error) error {
	prep, err := e.prepare(ctx, kind, req, s, m)
	if err != nil {
		return err
	}
	e.startMu.Lock()
	defer e.startMu.Unlock()
	return commit(prep)
}

// stamp applies Options.Principal to req (COR-21): the actor in ctx
// replaces req.Actor. It returns the caller's checker (nil: none).
func (e *executor) stamp(ctx context.Context, req *tasks.StartRequest) (rbac.Checker, error) {
	actor, who, ok := e.principal(ctx)
	if !ok {
		return nil, nil
	}
	req.Actor = actor
	return who, nil
}

// prepared is a validated start.
type prepared struct {
	d      *def
	req    tasks.StartRequest
	mode   tasks.Mode
	params json.RawMessage
	prio   tasks.Priority
	// batchFold: stageFold reads the queue through the batch's foldView, once
	// per batch, instead of afresh for this start (StartIn: a bulk start
	// stages many starts into one batch, fold_view.go).
	batchFold bool
	// origin is the RunRecord.Origin the start stages (starter.recordOrigin).
	origin string
	// windowChecked is the RunRecord.WindowChecked the start stages: the members
	// permitWindow checked the caller's grants against (a window a caller started).
	windowChecked []tasks.Kind
	// childrenChecked is the RunRecord.ChildrenChecked the start stages (childReach).
	childrenChecked []tasks.Kind
	// grants is the RunRecord.Grants the start stages (grantsOf).
	grants string
}

// prepare validates a start before anything is staged: the kind, held,
// the actor's permission, the mode, the params, the write set and a
// Fixer's plan reference.
func (e *executor) prepare(ctx context.Context, kind tasks.Kind, req tasks.StartRequest, s starter, m startMode) (prepared, error) {
	d, ok := e.defs[kind]
	if !ok {
		if e.held(kind) {
			return prepared{}, fmt.Errorf("%w: %s", ErrHeld, kind)
		}
		return prepared{}, fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	if e.held(kind) {
		return prepared{}, fmt.Errorf("%w: %s", ErrHeld, kind)
	}
	if req.Route != "" && (s.origin.kind != originRoute || s.origin.route != req.Route) {
		// Only Client.Start mints a route origin (routeOrigin); StartIn, the
		// relay, an outbox handler, Approve and rc.Enqueue never take an arm.
		return prepared{}, fmt.Errorf("%w: start %s: route arm %q named on a path that takes none", tasks.ErrNotPermitted, kind, req.Route)
	}
	if err := e.permit(d, req.Actor, s); err != nil {
		return prepared{}, err
	}
	windowChecked, err := e.permitWindow(d, s)
	if err != nil {
		return prepared{}, err
	}
	mode, ok := req.Mode.Mode()
	if !ok {
		if m != modeDefault {
			return prepared{}, tasks.ErrModeUnset
		}
		mode = tasks.ModePreview // rule 2: omitted mode is Preview for writers
		if d.readOnly {
			mode = tasks.ModeLive
		}
	}
	if d.c.Debounce != nil && mode != tasks.ModeLive {
		return prepared{}, fmt.Errorf("%w: %s", tasks.ErrDebounceLiveOnly, d.kind)
	}
	params := req.Params
	if len(params) == 0 {
		params = json.RawMessage("null")
	}
	if _, err := d.decode(params); err != nil {
		return prepared{}, err // 5T.5: not enqueued when validated at start
	}
	if _, err := e.writeSet(d, params); err != nil {
		return prepared{}, err
	}
	// A plan's apply run starts only through Approve (fail closed): no other
	// path may name a plan_ref, and a kind whose Approval requires a plan
	// cannot go Live any other way.
	switch {
	case m == modeApprove:
		if err := e.checkPlan(ctx, d, req.PlanRef); err != nil {
			return prepared{}, err
		}
	case req.PlanRef != "":
		return prepared{}, fmt.Errorf("%w: %s names plan %s", ErrApprovalRequired, d.kind, req.PlanRef)
	case mode == tasks.ModeLive && d.c.Approval != nil && d.c.Approval.PlanRequired:
		return prepared{}, fmt.Errorf("%w: %s", ErrPlanRequired, d.kind)
	}
	// PrioritySystem is core-only (tasks.PrioritySystem; 05-tasks 5T.3.1):
	// its runs take the reserved system workers, so a module kind may not
	// claim it, and a value past it would sort ahead of system runs in the
	// queue (^priority) while dispatch treats it as non-system.
	prio := req.Priority
	if err := permitPriority(d, prio); err != nil {
		return prepared{}, err
	}
	if prio == 0 {
		prio = d.c.Priority
	}
	if prio == 0 {
		prio = tasks.PriorityNormal
	}
	if req.Window != "" {
		if _, ok := e.defs[tasks.WindowKind(req.Window)]; !ok {
			return prepared{}, fmt.Errorf("%w: %q", tasks.ErrUnknownWindow, req.Window)
		}
	}
	return prepared{d: d, req: req, mode: mode, params: params, prio: prio, origin: s.recordOrigin(req.Actor), windowChecked: windowChecked,
		childrenChecked: e.childReach(d, req.Actor, s), grants: grantsOf(req.Actor, s)}, nil
}

// permitPriority refuses a priority past PrioritySystem on any kind and
// PrioritySystem on a module kind (zero: the definition's default).
func permitPriority(d *def, p tasks.Priority) error {
	switch {
	case p > tasks.PrioritySystem:
		return fmt.Errorf("%w: %d is not a priority", ErrInvalidPriority, p)
	case p == tasks.PrioritySystem && d.module != coreModule:
		return fmt.Errorf("%w: PrioritySystem is core-only and %s is a module kind", ErrInvalidPriority, d.kind)
	}
	return nil
}

// permitStart is the start permission rule. A module system actor may start
// only its module's kinds plus its manifest's TaskStarts, with the union of
// those kinds' Perms.Start minus core:admin and every AuthRequired scope
// (SEC2-15, COR3-10); any other actor needs s.who to satisfy Perms.Start
// when a checker is present. A child start (s.parent set, rc.Enqueue) is
// module code, so it must also pass the same rule for the module whose
// body makes it. The two rules intersect: when the parent's actor is a
// module system actor, the child must be within both modules' reach, so a
// module that starts another module's kind must list that kind's whole
// child closure in its own TaskStarts (fail closed). When the parent's
// actor is a person (a user or an API key), the module rule applies and the
// module's system actor, which holds no core:admin and no AuthRequired scope,
// is not asked for a child the person was checked for: the run's context
// carries no request principal, so the person's own grants are read at the
// start of the run tree instead (childReach). At a person's start the executor
// computes, with that person's own checker, which kinds of the transitive
// closure of the parent's Enqueues hold a Start requirement the person holds,
// and records them on the run (RunRecord.ChildrenChecked); every run enqueued
// from it inherits the list unchanged. A child of the run's own module that is
// listed there AND is declared in its immediate parent's Enqueues skips the
// system actor's requirement (the person holds it); any other child, an
// undeclared kind or a declared one the person did not hold when the run began,
// is judged by the module rule alone, so a child whose Perms.Start needs
// core:admin or an AuthRequired scope the person does not hold is refused, and
// a run's children are never wider than what the starter could start by hand.
//
// Who may be a system actor is not the request's to say. A start by the system
// actor of a module is admitted only where the executor vouches for it (vouchesFor):
// the checker is that module's own (a ModuleClient call), a handle the executor
// minted stamped an origin, or the start is an rc.Enqueue by a run. A start with
// no principal, no origin and no parent that names a person, or names no one, is
// refused ("no caller identity"): the executor does not wave through a call just
// because nothing identifies it.
//
// One exception to "the system actor must hold Perms.Start": a start whose
// origin the executor itself established, of a kind that carries
// Perms.SystemStart, by the module that owns the kind (admitsSystemStart). No
// other start takes it, and a person's or an API key's start of a flagged kind
// is judged on Perms.Start alone.
func (e *executor) permitStart(d *def, actor tasks.Actor, s starter) error {
	if p := s.parent; p != nil {
		checked := s.checkedByStarter(d, actor)
		if err := e.moduleReach(p.module, d, s.admitsSystemStart(d, actor) || checked); err != nil {
			if actor.AuthMethod != systemMethod && !checked && slices.Contains(p.c.Enqueues, d.kind) {
				return fmt.Errorf("%w (enqueued by %s): %s is a declared child of %s, but the person who started the run did not hold its start requirement when the run began", err, p.kind, d.kind, p.kind)
			}
			return fmt.Errorf("%w (enqueued by %s)", err, p.kind)
		}
		// A run the system started enqueues only what its definition declares: its
		// children take the system's authority, so what they may be is the
		// definition's to say (Common.Enqueues), not the body's.
		if systemOrigin(s.parentOrigin) && !slices.Contains(p.c.Enqueues, d.kind) {
			return fmt.Errorf("%w: %s enqueued by %s: a run the system started may enqueue only the kinds its definition declares in Enqueues, and %s does not declare %s",
				tasks.ErrNotPermitted, d.kind, p.kind, p.kind, d.kind)
		}
	}
	if actor.AuthMethod == systemMethod && actor.System != "" {
		// A system actor is a claim the request cannot be trusted to make: the
		// executor admits it only where it itself vouches for it.
		if !s.vouchesFor(actor) {
			return fmt.Errorf("%w: start %s: system actor with no origin", tasks.ErrNotPermitted, d.kind)
		}
		if _, declared := s.origin.targets[d.kind]; s.origin.kind == originOutbox && d.c.Perms.SystemStart != "" && d.module == actor.System && !declared {
			// A flagged kind of the actor's own module that no ConsumeIntoTask
			// consumer declared: a consumer's handler named it through
			// (*outbox.Tx).StartRun. Refused here, not left to the reach rule, which
			// would admit it whenever the module's system actor holds its Start
			// outright, and said apart because the cause is the declaration.
			return fmt.Errorf("%w: start %s: an outbox start takes a kind's SystemStart only for a declared ConsumeIntoTask target, and no consumer declares %s", tasks.ErrNotPermitted, d.kind, d.kind)
		}
		return e.moduleReach(actor.System, d, s.admitsSystemStart(d, actor))
	}
	if s.who == nil {
		// No checker. The one start that is judged without a caller's grants is a
		// child of a run (rc.Enqueue: the parent-reach rule above decided it, as the
		// run's context carries no request principal). Every other start with no
		// principal is a kernel-internal call that names no one, and is refused.
		if s.parent == nil {
			return fmt.Errorf("%w: start %s: no caller identity", tasks.ErrNotPermitted, d.kind)
		}
		return nil
	}
	if s.origin.kind == originRoute {
		// A route arm replaces Start (Perms.RouteStarts): the module's own route
		// gate is what HEAD asked, and an arm the kind does not declare is
		// refused, never judged on Start instead.
		arm, ok := d.c.Perms.RouteStarts[s.origin.route]
		if !ok {
			return fmt.Errorf("%w: start %s: route arm %q is not declared by the kind", tasks.ErrNotPermitted, d.kind, s.origin.route)
		}
		if !s.who.Satisfies(arm.Req) {
			return fmt.Errorf("%w: start %s through route arm %q", tasks.ErrNotPermitted, d.kind, s.origin.route)
		}
		return nil
	}
	if !s.who.Satisfies(d.c.Perms.Start) {
		return fmt.Errorf("%w: start %s", tasks.ErrNotPermitted, d.kind)
	}
	return nil
}

// childReach is the RunRecord.ChildrenChecked a start stages. A person's own
// start (a checker, an actor that is no module's system actor) of a run computes
// it: the kinds of the transitive closure of d's Enqueues, each checked once,
// that the starter's own checker satisfies the Start requirement of. A kind the
// starter lacks is not entered, so what only it would enqueue is never listed
// either. A child of such a run (s.parent set, the actor still no system actor)
// inherits the parent's list unchanged: the set is fixed for the run tree, so a
// grandchild is judged against what the person was checked for at the start, not
// against anything a body or a later grant changed. Every other start lists none.
func (e *executor) childReach(d *def, actor tasks.Actor, s starter) []tasks.Kind {
	if actor.AuthMethod == systemMethod {
		return nil
	}
	if s.parent != nil {
		return slices.Clone(s.parentInfo.childrenChecked)
	}
	if s.who == nil {
		return nil
	}
	return e.walkEnqueues(d, s.who.Satisfies)
}

// walkEnqueues is the one derivation of a run's checked children: the kinds of
// the transitive closure of d's Enqueues, each visited once, for which admit
// holds of the kind's Start requirement, sorted. A kind that is not admitted is
// not entered, so what only it would enqueue is not listed either. childReach
// asks it with the starter's own checker (what the person may start);
// coversEnqueues asks it with every requirement admitted (what the kind could
// ever enqueue), so "covers every declared child" is judged over the very
// closure the list was computed over, grandchildren included.
func (e *executor) walkEnqueues(d *def, admit func(rbac.Requirement) bool) []tasks.Kind {
	var (
		out   []tasks.Kind
		seen  = map[tasks.Kind]bool{}
		queue = slices.Clone(d.c.Enqueues)
	)
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if seen[k] {
			continue
		}
		seen[k] = true
		cd, ok := e.defs[k]
		if !ok || !admit(cd.c.Perms.Start) {
			continue
		}
		out = append(out, k)
		queue = append(queue, cd.c.Enqueues...)
	}
	slices.Sort(out)
	return out
}

// checkedByStarter reports whether an rc.Enqueue of d, made by a run a person
// started, is one the person was checked for: d is in the list recorded at the
// start (RunRecord.ChildrenChecked) and is declared by the run making the
// enqueue, so a sibling's declared child is not reachable from here.
func (s starter) checkedByStarter(d *def, actor tasks.Actor) bool {
	return actor.AuthMethod != systemMethod && s.parent != nil &&
		slices.Contains(s.parent.c.Enqueues, d.kind) && slices.Contains(s.parentInfo.childrenChecked, d.kind)
}

// vouchesFor reports whether the executor itself vouches for a start by the
// system actor of a module: its checker is that module's own (a ModuleClient
// call, module_client.go principal), a handle it minted stamped an origin
// (origin.go), or the start is an rc.Enqueue by a run (attempt.Enqueue is the
// only place parent is set). A start that merely states {system, X} in its
// request has none of the three.
func (s starter) vouchesFor(actor tasks.Actor) bool {
	if mc, ok := s.who.(moduleChecker); ok && mc.module == actor.System {
		return true
	}
	return s.origin.kind != originNone || s.parent != nil
}

// permitWindow is the extra start rule of a window kind. A window's run
// starts its members through StartIn, each as its own module's system actor,
// so the caller's permission to start the window (core:tasks.manage) says
// nothing about the members' Perms.Start; started by a person, the window
// would run kinds that person could not start. A start with a caller's
// checker therefore also needs every current member's Perms.Start (the
// scheduler's own start has no checker and is not asked). The check does not
// look at req.Trigger: the caller states that, and a client-supplied
// TriggerWindow must not skip it. It fails closed on a missing member list
// and on a member with no definition. The membership is read at start and the
// members it checked are returned, for the run record (RunRecord.WindowChecked):
// a member of that run takes its kind's Perms.SystemStart only if it is listed
// there, because the person was checked for exactly those kinds. A member that
// joins the window after the start is not listed, so it is judged on its
// Perms.Start like any start of the system actor and, when that asks for an
// AuthRequired scope, refused: it fails closed instead of running under an
// authority the person never had. A window the schedule opens records none: its
// members take the schedule's own origin (the window is a schedule, 5T.3.8).
func (e *executor) permitWindow(d *def, s starter) ([]tasks.Kind, error) {
	name, ok := tasks.WindowName(d.kind)
	if !ok {
		return nil, nil
	}
	if s.who == nil {
		// No checker to hold the members' Perms.Start: only the scheduler's own
		// window start, which carries the schedule origin, is admitted. Keyed on the
		// origin, never on the absence of a checker.
		if s.origin.kind != originSchedule {
			return nil, fmt.Errorf("%w: start %s: a window starts only from the schedule or from a caller who holds its members' start requirements", tasks.ErrNotPermitted, d.kind)
		}
		return nil, nil
	}
	if e.opts.WindowMembers == nil {
		return nil, fmt.Errorf("%w: start %s: the executor was built without a window member list", tasks.ErrNotPermitted, d.kind)
	}
	members := e.opts.WindowMembers(name)
	checked := make([]tasks.Kind, 0, len(members))
	for _, k := range members {
		m, ok := e.defs[k]
		if !ok {
			return nil, fmt.Errorf("%w: start %s: member %s has no definition to check", tasks.ErrNotPermitted, d.kind, k)
		}
		if !s.who.Satisfies(m.c.Perms.Start) {
			return nil, fmt.Errorf("%w: start %s: the window runs %s, whose start requirement the caller does not hold", tasks.ErrNotPermitted, d.kind, k)
		}
		// Defence in depth: P7 refuses a floor on a kind with a Schedule, and a
		// window's members are scheduled kinds, so no member carries one. A member
		// that did is held to its floor as a direct start would be.
		if f, ok := e.floors[k]; ok {
			if err := judgeFloor(k, f, s.who, tasks.Actor{}, ""); err != nil {
				return nil, err
			}
		}
		checked = append(checked, k)
	}
	return checked, nil
}

// moduleReach is SEC2-15's start rule for module: d is one of its own
// kinds or listed in its manifest's TaskStarts, and its system actor's
// checker holds d's start requirement. exempt says the start's origin lets d's
// Perms.SystemStart apply (starter.admitsSystemStart): the requirement is then
// not asked of the actor. It never lifts the kind gate, so a listed foreign
// kind never takes it.
func (e *executor) moduleReach(module string, d *def, exempt bool) error {
	if d.module != module && !slices.Contains(e.starts[module], d.kind) {
		return fmt.Errorf("%w: module %s may not start %s (not its kind, not in TaskStarts)", tasks.ErrNotPermitted, module, d.kind)
	}
	if exempt && d.module == module {
		return nil
	}
	if !e.systemChecker(module).Satisfies(d.c.Perms.Start) {
		return fmt.Errorf("%w: module %s's system actor does not hold %s's start requirement", tasks.ErrNotPermitted, module, d.kind)
	}
	return nil
}

// systemPerms is the union of the start requirements of module's own kinds and
// its TaskStarts, minus core:admin and every scope the catalog marks
// AuthRequired (authz.ForSystem refuses the whole set if handed either).
func (e *executor) systemPerms(module string) []rbac.Permission {
	var perms []rbac.Permission
	add := func(k tasks.Kind) {
		if d, ok := e.defs[k]; ok {
			perms = append(perms, d.c.Perms.Start.Permissions()...)
		}
	}
	for k, d := range e.defs {
		if d.module == module {
			add(k)
		}
	}
	for _, k := range e.starts[module] {
		add(k)
	}
	var keep []rbac.Permission
	for _, p := range perms {
		if p == rbac.CoreAdmin || slices.Contains(keep, p) {
			continue
		}
		if e.opts.Catalog != nil {
			if spec, ok := e.opts.Catalog.Lookup(p); ok && spec.AuthRequired {
				continue
			}
		}
		keep = append(keep, p)
	}
	return keep
}

// systemChecker builds module's system actor checker for a START: what
// systemPerms holds. It is what lets the module start the kinds it owns and the
// kinds its manifest lists in TaskStarts, and nothing else reads it.
func (e *executor) systemChecker(module string) rbac.Checker {
	return authz.ForSystem(e.opts.Catalog, e.systemPerms(module))
}

// opsChecker builds module's checker for every operation that is not a start:
// viewing, cancelling, discarding and deciding runs, pausing. It is systemPerms
// narrowed to the module's own namespace, so a module whose TaskStarts name a
// kind that starts under core:tasks.manage, core:tasks.view or any other core:*
// scope (the kernel refuses such a listing at boot; this is the executor's own
// defense) can start that kind and still cannot view or manage runs of other
// modules, or pause the executor. A scope of another namespace is what the start
// needed, not a right over the runs. "core" is a reserved module ID, so no
// module's namespace is core's.
//
// It also holds the Perms.Manage scopes of the module's own kinds (never of a
// TaskStarts kind), under the same namespace and AuthRequired filters: run
// control asks for Manage AND the operation's own requirement (F5-18 M1), and a
// module controls the runs of its own kinds as it did before Manage existed.
func (e *executor) opsChecker(module string) rbac.Checker {
	perms := e.systemPerms(module)
	for _, d := range e.defs {
		if d.module == module {
			perms = append(perms, d.c.Perms.Manage.Permissions()...)
		}
	}
	var keep []rbac.Permission
	for _, p := range perms {
		if ns, _, _ := strings.Cut(string(p), ":"); ns != module || slices.Contains(keep, p) {
			continue
		}
		if e.opts.Catalog != nil {
			if spec, ok := e.opts.Catalog.Lookup(p); ok && spec.AuthRequired {
				continue
			}
		}
		keep = append(keep, p)
	}
	return authz.ForSystem(e.opts.Catalog, keep)
}

// writeSet is a run's dispatch write set (5T.3.4): Subjects(params) when
// the definition narrows it, else its declared Effects.Writes. Subjects
// outside the declared write kinds are refused.
func (e *executor) writeSet(d *def, params json.RawMessage) ([]entity.Ref, error) {
	if d.c.Subjects == nil {
		return d.writes, nil
	}
	refs, err := d.c.Subjects(params)
	if err != nil {
		return nil, fmt.Errorf("executor: %s: Subjects: %w", d.kind, err)
	}
	for _, r := range refs {
		if !declared(d.writes, r) {
			return nil, fmt.Errorf("%w: %s: subject %s is outside Effects.Writes", tasks.ErrOutsideEffects, d.kind, tasks.FormatRef(r))
		}
	}
	return refs, nil
}

// declared reports whether r is inside a declared write set: a declared
// kind-wide ref covers every ID of its kind; an ID ref covers only itself.
func declared(set []entity.Ref, r entity.Ref) bool { return tasks.Covers(set, r) }

// checkPlan is the Approval rule for a Live Fixer start (5T.3.7, SEC-24):
// with PlanRequired, PlanRef must name a succeeded Preview run of the same
// kind that finished within MaxPlanAge (0 = 7 days).
func (e *executor) checkPlan(ctx context.Context, d *def, ref tasks.RunID) error {
	a := d.c.Approval
	if ref == "" {
		return fmt.Errorf("%w: %s", ErrPlanRequired, d.kind)
	}
	plan, err := e.runs.Get(ctx, ref)
	if err != nil {
		return fmt.Errorf("%w: %v", tasks.ErrPlanInvalid, err)
	}
	if plan.ID != ref {
		// The reader refuses a row under another run's key (tasks.ErrRunMalformed);
		// a RunStore that does not is not trusted to have.
		return fmt.Errorf("%w: the record read for %s names run %s", tasks.ErrPlanInvalid, ref, plan.ID)
	}
	if plan.Kind != d.kind || plan.Mode != tasks.ModePreview || plan.State != tasks.StateSucceeded {
		return fmt.Errorf("%w: %s is a %s %s run, %s", tasks.ErrPlanInvalid, ref, plan.Mode, plan.Kind, plan.State)
	}
	maxAge := tasks.DefaultMaxPlanAge
	if a != nil && a.MaxPlanAge > 0 {
		maxAge = a.MaxPlanAge
	}
	age := e.now().Sub(plan.Finished)
	if age < 0 {
		// A plan cannot finish in the future: a record that says so was not written
		// by this executor's clock, and a negative age would pass the limit below.
		return fmt.Errorf("%w: %s claims to have finished %s from now", tasks.ErrPlanInvalid, ref, (-age).Round(time.Second))
	}
	if age > maxAge {
		return fmt.Errorf("%w: %s finished %s ago (max %s)", tasks.ErrPlanTooOld, ref, age.Round(time.Second), maxAge)
	}
	return e.undecided(ctx, ref)
}

// The events Approve records on a plan run: its one decision.
const (
	eventApprove = "approve"
	eventReject  = "reject"
)

// planVerdict is a plan run's decision event: the first approve or reject event
// on it, or decided false while it is undecided.
func planVerdict(ctx context.Context, runs tasks.RunStore, id tasks.RunID) (ev tasks.RunEvent, decided bool, err error) {
	q := tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}
	for {
		n := 0
		for p, err := range runs.Pages(ctx, id, q) {
			if err != nil {
				return tasks.RunEvent{}, false, err
			}
			n++
			q.After = p.Key
			if ev := p.Event; ev.Event == eventApprove || ev.Event == eventReject {
				return ev, true, nil
			}
		}
		if n < 1000 {
			return tasks.RunEvent{}, false, nil
		}
	}
}

// planDecision is a plan run's decision: the name of the first approve or reject
// event on it, or "" while it is undecided.
func (e *executor) planDecision(ctx context.Context, id tasks.RunID) (string, error) {
	ev, _, err := planVerdict(ctx, e.runs, id)
	return ev.Event, err
}

// undecided refuses a plan that already carries its decision: a rejected
// plan with tasks.ErrPlanRejected (naming the rejection's reason when it has one,
// which is how a plan a restore ended says why), an approved one with
// tasks.ErrPlanDecided.
func (e *executor) undecided(ctx context.Context, id tasks.RunID) error {
	ev, _, err := planVerdict(ctx, e.runs, id)
	switch {
	case err != nil:
		return err
	case ev.Event == eventReject && ev.Reason != "":
		return fmt.Errorf("%w: %s: %s", tasks.ErrPlanRejected, id, ev.Reason)
	case ev.Event == eventReject:
		return fmt.Errorf("%w: %s", tasks.ErrPlanRejected, id)
	case ev.Event == eventApprove:
		return fmt.Errorf("%w: %s", tasks.ErrPlanDecided, id)
	}
	return nil
}

// idemRecord is an idem/<kind>/<key> value.
//
// Actor and Grants are the principal the key was first used by (the start's actor
// and its grants digest, RunRecord.Grants). A replay is handed the run only to
// that same principal; a record written before they existed has neither, so it
// matches no principal and its key is refused until it expires (fail closed).
type idemRecord struct {
	Run     tasks.RunID `json:"run"`
	Expires time.Time   `json:"expires"`
	Actor   tasks.Actor `json:"actor"`
	Grants  string      `json:"grants,omitempty"`
}

// stageStart stages one validated start into b: an idempotency replay, a
// dedupe fold or merge into a queued run of the kind, or a fresh insert.
func (e *executor) stageStart(ctx context.Context, b *storage.Batch, p prepared) (tasks.RunRef, error) {
	kind := p.d.kind
	if p.d.c.Debounce != nil {
		// A start of a Debounce kind holds its subjects and makes no run
		// (debounce.go). It is before the idempotency read on purpose: there is
		// no run for a key to name, and a repeat of the start merges into the
		// same hold rows anyway.
		return e.stageArrival(ctx, b, p)
	}
	var idemKey []byte
	if p.req.IdempotencyKey != "" {
		if e.idem == nil {
			return tasks.RunRef{}, errors.New("executor: idempotency keys need Options.Keyspace")
		}
		idemKey = taskstore.IdemKey(string(kind), p.req.IdempotencyKey)
		v, found, err := e.idem.ReadForUpdate(ctx, b, idemKey)
		if err != nil {
			return tasks.RunRef{}, err
		}
		if found {
			var rec idemRecord
			if json.Unmarshal(v, &rec) == nil && e.now().Before(rec.Expires) {
				if rec.Actor != p.req.Actor || rec.Grants != p.grants {
					// The key is another principal's (or the same actor under other
					// grants): their run is never handed back, and this start is not
					// staged either.
					return tasks.RunRef{}, fmt.Errorf("%w: %s", ErrIdempotencyConflict, kind)
				}
				return tasks.RunRef{ID: rec.Run, Existing: true}, nil
			}
		}
	}
	// An apply run (PlanRef set: only Approve sets it) is always a new run:
	// it never folds into a queued or running run, and stageFold never folds
	// a start into one, so one plan's approval can never land on another's
	// run.
	if p.req.PlanRef == "" {
		ref, ok, err := e.stageFold(ctx, b, p)
		if err != nil || ok {
			if err == nil && idemKey != nil {
				err = e.stageIdem(b, idemKey, ref.ID, p)
			}
			return ref, err
		}
	}
	id, err := e.runs.NewID(ctx)
	if err != nil {
		return tasks.RunRef{}, err
	}
	rec := tasks.RunRecord{
		ID: id, Kind: kind, Mode: p.mode, State: tasks.StateQueued, Actor: p.req.Actor,
		Trigger: p.req.Trigger, Parent: p.req.Parent, PlanRef: p.req.PlanRef, Created: e.now(),
		Priority: p.prio, Params: p.params, Origin: p.origin, WindowChecked: p.windowChecked, ChildrenChecked: p.childrenChecked, Grants: p.grants,
		Window: p.req.Window,
	}
	if rec.Trigger == "" {
		rec.Trigger = tasks.TriggerManual
	}
	if err := e.runs.Insert(ctx, b, rec); err != nil {
		return tasks.RunRef{}, err
	}
	e.emitRunChanged(ctx, rec)
	if idemKey != nil {
		if err := e.stageIdem(b, idemKey, id, p); err != nil {
			return tasks.RunRef{}, err
		}
	}
	return tasks.RunRef{ID: id}, nil
}

func (e *executor) stageIdem(b *storage.Batch, key []byte, id tasks.RunID, p prepared) error {
	v, err := json.Marshal(idemRecord{Run: id, Expires: e.now().Add(e.config().IdempotencyTTL), Actor: p.req.Actor, Grants: p.grants})
	if err != nil {
		return err
	}
	return e.idem.Set(b, key, v)
}

// stageFold folds a start into an unfinished run of the same kind and mode
// under the kind's DedupePolicy (05-tasks; v2 EnqueueOp's dedupe,
// DedupeQueuedRuns, DedupeSameActorOnly, MergeQueuedParams). The zero
// policy folds into a queued or running run whose params are
// byte-identical; AnyParams folds into a queued or running run whatever its
// params; Key folds only into a queued run with an equal key; Merge unions
// the start into a queued run (a queued→queued transition) and is never
// called for a running run, which takes the start only on identical params.
// SameActorOnly narrows every rule to runs of the same actor and permission
// set (mayFoldInto). Queued runs
// are tried first, in dispatch order, so with a Merge kind an identical
// start may merge into a queued run rather than fold into the running one.
// A fold into a running run is a read with no write: a run that ends
// between the read and the return is still handed back as Existing (v2
// parity). waiting_deps and stopping runs are not fold targets.
//
// What may fold into a run that carries a checked set (ChildrenChecked,
// WindowChecked, Grants: what the person who started it was checked for) is
// mayFoldInto's rule, applied on both the queued and the running path and before
// any match or merge. A start it does not take is not refused: with no fold
// target it inserts a new run of its own, which is the zero policy's ordinary
// no-match outcome, and the two runs are serialised by the kind's
// ConcurrencyKey and write set like any two runs of the kind.
func (e *executor) stageFold(ctx context.Context, b *storage.Batch, p prepared) (tasks.RunRef, bool, error) {
	pol := p.d.c.Dedupe
	var want string
	if pol.Key != nil {
		k, err := pol.Key(p.params)
		if err != nil {
			return tasks.RunRef{}, false, fmt.Errorf("executor: %s: Dedupe.Key: %w", p.d.kind, err)
		}
		want = k
	}
	var view *foldView
	if p.batchFold {
		view = e.folds.of(b, func() *foldView { return e.loadFoldView(ctx) })
	}
	for i, cur := range e.queuedForFold(ctx, view) {
		if cur.Kind != p.d.kind || cur.Mode != p.mode || cur.PlanRef != "" {
			continue // a plan's apply run takes no fold (stageStart)
		}
		if cur.FinishOnly {
			continue // it leases no work: a start folded into it would run nothing (HEAD's v3 defs fold nothing into one, registry/finish.go:63-64)
		}
		verdict := e.mayFoldInto(p, cur)
		if verdict == foldNo {
			continue
		}
		match := pol.AnyParams || pol.Merge != nil
		if !match && pol.Key != nil {
			var k string
			var err error
			if view != nil {
				k, err = view.key(p.d.kind, i, pol.Key)
			} else {
				k, err = pol.Key(cur.Params)
			}
			match = err == nil && k == want
		}
		if !match && pol.Key == nil {
			match = bytes.Equal(cur.Params, p.params)
		}
		if !match {
			continue
		}
		if pol.Merge != nil {
			merged, ok, err := pol.Merge(cur.Params, p.params)
			if err != nil {
				return tasks.RunRef{}, false, fmt.Errorf("executor: %s: Dedupe.Merge: %w", p.d.kind, err)
			}
			if !ok {
				continue
			}
			next := cur
			next.Params = merged
			next.Seq.Event = cur.Seq.Event + 1
			want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
			if err := e.runs.Transition(ctx, b, cur.ID, want, next); err != nil {
				return tasks.RunRef{}, false, err
			}
			ev := tasks.RunEvent{From: cur.State, To: cur.State, Event: "merge", At: e.now()}
			if err := e.runs.AppendEvent(ctx, b, cur.ID, next.Seq.Event, ev); err != nil {
				return tasks.RunRef{}, false, err
			}
			if view != nil {
				view.merged(i, next)
			}
			e.emitRunChanged(ctx, next)
		}
		if verdict == foldAttach {
			if err := e.stageAttach(ctx, b, cur.ID, p.req.Actor); errors.Is(err, tasks.ErrRunConflict) {
				continue // the run moved or ended under the read: not a target
			} else if err != nil {
				return tasks.RunRef{}, false, err
			}
		}
		return tasks.RunRef{ID: cur.ID, Existing: true}, true, nil
	}
	if pol.Key != nil {
		return tasks.RunRef{}, false, nil // a Key folds into a queued run only
	}
	// The kind's running runs: at most one per worker, so the limit is
	// never the bound.
	q := tasks.RunQuery{Kinds: []tasks.Kind{p.d.kind}, States: []tasks.RunState{tasks.StateRunning}, Limit: runningFoldLimit}
	for cur, err := range e.runs.List(ctx, q) {
		if err != nil {
			continue // undecodable: hidden (5T.5)
		}
		if cur.Kind != p.d.kind || cur.State != tasks.StateRunning || cur.Mode != p.mode || cur.PlanRef != "" || cur.FinishOnly {
			continue // a finish-only attempt runs no work for the start either
		}
		if e.endHeld(cur) != "" {
			continue // its end is unstored (end_hold.go): one that re-queues it was tried under the queued rule above, one that terminates it is not a run to fold into
		}
		verdict := e.mayFoldInto(p, cur)
		if verdict == foldNo {
			continue
		}
		if pol.AnyParams || bytes.Equal(cur.Params, p.params) {
			if verdict == foldAttach {
				if err := e.stageAttach(ctx, b, cur.ID, p.req.Actor); errors.Is(err, tasks.ErrRunConflict) {
					continue
				} else if err != nil {
					return tasks.RunRef{}, false, err
				}
			}
			return tasks.RunRef{ID: cur.ID, Existing: true}, true, nil
		}
	}
	return tasks.RunRef{}, false, nil
}

// foldVerdict is what mayFoldInto says of a start meeting an unfinished run.
type foldVerdict uint8

const (
	foldNo     foldVerdict = iota // not taken: with no other target the start inserts a run of its own
	foldSame                      // taken as a start of the same principal would be (HEAD's dedupe)
	foldAttach                    // taken, and recorded on the run as another principal attaching (an "attach" event)
)

// carriesSet reports whether a run, or the start that would stage one, carries a
// checked set for a kind that has one to carry: grants (a checker was present at
// the start, or inherited from the run tree's starter) or a non-empty
// ChildrenChecked or WindowChecked. "Checked, and held none of the children" is a
// set (its grants are non-empty); "no checker" (a schedule, outbox or module-client
// start, or a record from before the fields) is not.
func carriesSet(grants string, children, window []tasks.Kind) bool {
	return grants != "" || len(children) > 0 || len(window) > 0
}

// hasCheckedSet reports whether runs of d can carry a checked set at all: the
// kind declares children, or it is a window kind.
func hasCheckedSet(d *def) bool {
	if len(d.c.Enqueues) > 0 {
		return true
	}
	_, window := tasks.WindowName(d.kind)
	return window
}

// originKindOf is the kind of a recorded origin ("schedule", "outbox", "child",
// "service", "window-member", ... or "" for a person's, an API key's or a module
// client's start): what is before the first colon.
func originKindOf(recorded string) string {
	kind, _, _ := strings.Cut(recorded, ":")
	return kind
}

// scheduleDriven reports whether a start came through the scheduler: its tick
// (schedule origin) or a window's member start (window-member origin).
func scheduleDriven(recorded string) bool {
	switch originKindOf(recorded) {
	case "schedule", "window-member":
		return true
	}
	return false
}

// systemStartOrigin reports whether a start's recorded origin is a system one: the
// scheduler's tick or window member, the outbox's dispatch, a core service's
// stage, or a child of a system run.
func systemStartOrigin(recorded string) bool {
	switch originKindOf(recorded) {
	case "schedule", "window-member", "outbox", "service", "child":
		return true
	}
	return false
}

// coversEnqueues reports whether a checked set covers every kind d could enqueue,
// the closure included: the run holding it does the complete work, so a start
// that meets it has nothing left to add. For a window kind it is every member the
// window would start now.
func (e *executor) coversEnqueues(d *def, children, window []tasks.Kind) bool {
	if name, ok := tasks.WindowName(d.kind); ok {
		if e.opts.WindowMembers == nil {
			return false
		}
		for _, m := range e.opts.WindowMembers(name) {
			if !slices.Contains(window, m) {
				return false
			}
		}
		return true
	}
	for _, k := range e.walkEnqueues(d, func(rbac.Requirement) bool { return true }) {
		if !slices.Contains(children, k) {
			return false
		}
	}
	return true
}

// mayFoldInto says whether p's start may be folded into the unfinished run cur at
// all, before its params are looked at. Everything it reads was stamped on cur at
// its own start, never anything a body or a later grant changed.
//
// SameActorOnly: the same actor AND the same permission set (Grants), as HEAD's
// sameActorAndPermissions compared the account and the permission list. A kind
// that opts in must not hand one requester another's run.
//
// A kind that can carry a checked set (it declares Enqueues, or is a window) is
// held to a two-sided rule. A run that carries a set (ChildrenChecked,
// WindowChecked, or the grants of a checker that held none of the children) was
// admitted for exactly what its starter held, and a start that would stage a set
// of its own would otherwise be served under the other's. So when EITHER side
// carries a set, a fold needs the same actor, the same origin kind (a person's
// params must not land in a schedule-origin run and take its SystemStart
// children) and the same members, in any order. A start that does not fold is not
// refused: with no other target it inserts a run of its own, serialised behind the
// first by the kind's ConcurrencyKey and write set like any two runs of the kind.
// A same actor whose grants changed since gets the set it holds now, in a run of
// its own. Two sides that carry no set (system, schedule and outbox starts)
// still fold as the zero policy always did.
//
// The two exceptions fold across the principal because the run that is met does
// the complete work, over a set that covers every kind the start could add:
//
//   - A scheduled tick or window member (schedule or window-member origin) meets a
//     person's active run whose own set covers every declared child, the closure
//     included. The schedule is skipped, as HEAD's "already active; skipped" does
//     (the scheduler records the run id), instead of running the same work again
//     under a narrower authority.
//   - A person's start (a start that stages a set, the parent's own Start already
//     passed in prepare) meets an active run the scheduler's tick started
//     (schedule origin, the module's system actor), and the person's own
//     computed set covers every declared child: the person attaches to the
//     scheduled run (foldAttach, recorded in its event log). A person who held
//     less than every child gets a run of their own. What Existing=true gives the
//     attached person is what the same person already had: the executor's cancel,
//     decide and view rules read the kind's requirements and the actor, never who
//     attached.
func (e *executor) mayFoldInto(p prepared, cur tasks.RunRecord) foldVerdict {
	if cur.State == tasks.StateQueued && !cur.WindowReleased && cur.Window != p.req.Window {
		return foldNo // one waits for tonight, the other should run now
	}
	if p.d.c.Dedupe.SameActorOnly && (cur.Actor != p.req.Actor || cur.Grants != p.grants) {
		return foldNo
	}
	if !hasCheckedSet(p.d) {
		return foldSame
	}
	curSet := carriesSet(cur.Grants, cur.ChildrenChecked, cur.WindowChecked)
	newSet := carriesSet(p.grants, p.childrenChecked, p.windowChecked)
	switch {
	case !curSet && !newSet:
		// No set on either side, but a start with a system origin (schedule,
		// window-member, outbox, service, or a child of a system run) is held to its
		// own origin: the run that absorbs it stages the work, and only a run whose
		// recorded origin is a system one gives its children the system's
		// SystemStart exemption (recordOrigin, admitsSystemStart). A tick folded
		// into a module-client run (origin "") would be skipped, and the absorbing
		// run's first flagged child refused, so the tick's work would never run. It
		// takes a run of its own instead, which waits behind the first on the
		// kind's ConcurrencyKey (every kind that declares Enqueues has one, and a
		// parent that awaits keeps its key through its children). A start without a
		// system origin (a module client, a person) keeps folding into any run.
		if systemStartOrigin(p.origin) && originKindOf(cur.Origin) != originKindOf(p.origin) {
			return foldNo
		}
		return foldSame
	case curSet && !newSet && scheduleDriven(p.origin) && e.coversEnqueues(p.d, cur.ChildrenChecked, cur.WindowChecked):
		return foldSame
	case newSet && !curSet && cur.Actor.AuthMethod == systemMethod && cur.Origin == recordedSchedule && e.coversEnqueues(p.d, p.childrenChecked, p.windowChecked):
		return foldAttach
	}
	if curSet == newSet && cur.Actor == p.req.Actor && originKindOf(cur.Origin) == originKindOf(p.origin) &&
		sameKinds(cur.ChildrenChecked, p.childrenChecked) && sameKinds(cur.WindowChecked, p.windowChecked) {
		return foldSame
	}
	return foldNo
}

// sameKinds reports whether a and b hold the same kinds, in any order.
func sameKinds(a, b []tasks.Kind) bool {
	if len(a) != len(b) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// grantsOf is the RunRecord.Grants a start stages: a digest of s.who's concrete
// scopes, so two starts compare as holding the same permission set. A start with
// no checker has none (""), and neither has a module's system actor, whose checker
// (a module client's) is the module's reach and not a person's permission set: a
// run it starts is a system run, with no set to carry, as childReach lists no
// children for it. A child of a run (s.parent set) takes its parent's, as its
// ChildrenChecked does: the run tree is judged by what its starter held.
func grantsOf(actor tasks.Actor, s starter) string {
	if actor.AuthMethod == systemMethod {
		return ""
	}
	if s.parent != nil {
		return s.parentInfo.grants
	}
	if s.who == nil {
		return ""
	}
	held := s.who.Concrete()
	names := make([]string, len(held))
	for i, h := range held {
		names[i] = string(h)
	}
	slices.Sort(names)
	sum := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return "g1:" + hex.EncodeToString(sum[:])
}

// stageAttach records, in cur's event log and inside the start's own batch, that
// another principal's start was folded into it ("attach": the event carries the
// attacher as its actor, At stamps when). It reads the run afresh and stages the
// same guarded transition move does, so a run that moved or ended under the
// read is tasks.ErrRunConflict and the caller does not fold into it.
func (e *executor) stageAttach(ctx context.Context, b *storage.Batch, id tasks.RunID, by tasks.Actor) error {
	cur, err := e.runs.Get(ctx, id)
	if err != nil {
		return err
	}
	if cur.State.Terminal() {
		return fmt.Errorf("%w: run %s is %s", tasks.ErrRunConflict, id, cur.State)
	}
	next := cur
	next.Seq.Event = cur.Seq.Event + 1
	want := tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}
	if err := e.runs.Transition(ctx, b, id, want, next); err != nil {
		return err
	}
	if again, err := e.runs.Get(ctx, id); err != nil {
		return err
	} else if again.Seq.Event != cur.Seq.Event {
		return fmt.Errorf("%w: run %s moved while the attach was staged", tasks.ErrRunConflict, id)
	}
	ev := tasks.RunEvent{From: cur.State, To: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch, Event: "attach", At: e.now(), Actor: &by}
	return e.runs.AppendEvent(ctx, b, id, next.Seq.Event, ev)
}

// queuedForFold yields the runs stageFold tries under the queued rule, in
// dispatch order, with each one's index into view (-1 without one: nothing is
// memoised): the queued runs, then the held runs whose end re-queues them
// (heldRequeues), which are queued runs in everything but the stored state. One
// loop body judges both, so a held row is folded into exactly when the same row
// queued would be, and a hold is never a way around a rule the queued path
// applies. An undecodable run is hidden (5T.5).
func (e *executor) queuedForFold(ctx context.Context, view *foldView) iter.Seq2[int, tasks.RunRecord] {
	return func(yield func(int, tasks.RunRecord) bool) {
		if view != nil {
			for i, r := range view.runs {
				if !yield(i, r) {
					return
				}
			}
			return
		}
		for r, err := range e.runs.Queued(ctx) {
			if err != nil {
				continue
			}
			if !yield(-1, r) {
				return
			}
		}
		for _, r := range e.heldRequeues(ctx) {
			if !yield(-1, r) {
				return
			}
		}
	}
}

// loadFoldView reads the queued runs, and the held runs that re-queue, once,
// for a batch's foldView.
func (e *executor) loadFoldView(ctx context.Context) *foldView {
	v := &foldView{keys: map[tasks.Kind][]foldKeyVal{}}
	for r, err := range e.runs.Queued(ctx) {
		if err != nil {
			continue // undecodable: hidden (5T.5)
		}
		v.runs = append(v.runs, r)
	}
	v.runs = append(v.runs, e.heldRequeues(ctx)...)
	return v
}

// runningFoldLimit caps stageFold's read of a kind's running runs (the
// store's own cap); the worker count bounds them far below it.
const runningFoldLimit = 1000
