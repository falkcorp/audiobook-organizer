// file: core/internal/executor/floor.go
// version: 1.1.0
// guid: 3e9b7d14-6a2c-4f85-b1e0-8c4d2a7f5b96
// last-edited: 2026-12-06

package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The app's start FLOOR (app.Options.TaskStartCoRequirements; design
// task-start-app-corequirement v1.5.1, option (c)). A floored kind's fresh
// start must hold the floor on top of Perms.Start, each judged by its own
// Satisfies call (never one merged AllOf: the auth-disabled checker drops an
// AllOf's AuthRequired members, so a merge could widen). The floor lives
// outside Perms, so cancel, decide, reject and a module system actor's grants
// (systemPerms) never read it.
//
// Whether a start is floored is keyed on the start's ORIGIN, the one the
// executor itself minted (origin.go), never on Actor.System and never on
// whether a checker is present: a request can name any actor, and a missing
// checker is a reason to refuse, not to skip.

// permit is the start judgement prepare applies: Perms.Start (permitStart), then
// the app's floor (permitFloor) only once Start passed, so a caller short of
// both gets Start's answer.
func (e *executor) permit(d *def, actor tasks.Actor, s starter) error {
	if err := e.permitStart(d, actor, s); err != nil {
		return err
	}
	return e.permitFloor(d, actor, s)
}

// floorSkip reports whether a start's origin exempts it from the app floor. r is
// s.recordOrigin(actor), the value prepare stages. Each case is an origin only a
// minted handle or a system-origin parent writes (origin.go), never a request:
//
//   - the scheduler's tick or a schedule-opened window (schedule);
//   - the relay's dispatch of a ConsumeIntoTask consumer (outbox);
//   - an rc.Enqueue by a run the system started (child:<run>), recorded only for
//     a system actor under a system-origin parent;
//   - a core service's stage, only under the declaration conditions that grant
//     Perms.SystemStart (an undeclared stage still records service:, and skips
//     nothing);
//   - the relay's nudge (relay-nudge): its handle starts only the relay kind it
//     was minted for (runsHandle.Start), so the skip reaches no other kind;
//   - the executor's own flush of a Debounce kind (debounce): each held subject
//     was admitted, floor included, when it arrived.
//
// A window member started from a run a person began (window-member:) does not
// skip: a member declares a Schedule, so P7 never lets it carry a floor, and a
// start that did reach here with one fails closed.
func floorSkip(d *def, s starter, r string) bool {
	switch {
	case r == recordedSchedule:
		return s.origin.kind == originSchedule
	case r == recordedOutbox:
		return s.origin.kind == originOutbox
	case strings.HasPrefix(r, recordedChild):
		return true
	case strings.HasPrefix(r, recordedService):
		o := s.origin
		return o.kind == originService && o.declares != nil && o.parentRun != "" && o.declares(d.kind)
	case r == recordedRelayNudge:
		return s.origin.kind == originRelayNudge
	case r == recordedDebounce:
		return s.origin.kind == originDebounce
	}
	return false
}

// permitFloor judges kind d's floor for this start (design 4.1), in order:
//
//  1. a floor-skipping origin (floorSkip): no floor;
//
//  2. a route origin (route:<name>, F5-18 RouteStarts) naming an arm the kind
//     declares: no floor (permitStart judged the arm's Req in place of Start);
//     one naming an undeclared arm is refused;
//
//  3. an rc.Enqueue (s.parent set) with no skip origin: the child's floor must be
//     covered by what its parent was admitted on (childFloor). Before 4-6: an
//     enqueue has no checker and carries the parent run's actor;
//
//  4. a module system actor with a checker (a ModuleClient call outside a
//     request): judged against that ACTOR's module's system grants, the grants
//     that vouched for the start (moduleReach);
//
//     4'. a module system actor with no checker and no skip origin (a forged
//     {system, m}, a plain StartIn, an undeclared service stage): refused;
//
//  5. any other actor with a checker (session, API key, auth-off, approve's
//     apply run): the checker must satisfy the floor;
//
//  6. any other actor with no checker: refused, nothing can judge the floor.
func (e *executor) permitFloor(d *def, actor tasks.Actor, s starter) error {
	floor, ok := e.floors[d.kind]
	if !ok {
		return nil
	}
	if floorSkip(d, s, s.recordOrigin(actor)) {
		return nil
	}
	if s.origin.kind == originRoute {
		if _, ok := d.c.Perms.RouteStarts[s.origin.route]; ok {
			return nil
		}
		return floorRefusal(d.kind, floor, firstScope(floor), actor, "")
	}
	if s.parent != nil {
		return e.childFloor(d, floor, actor, s)
	}
	if actor.AuthMethod == systemMethod && actor.System != "" {
		if s.who == nil {
			return floorRefusal(d.kind, floor, firstScope(floor), actor, "")
		}
		return judgeFloor(d.kind, floor, e.systemChecker(actor.System), actor, "")
	}
	if s.who == nil {
		return floorRefusal(d.kind, floor, firstScope(floor), actor, "")
	}
	return judgeFloor(d.kind, floor, s.who, actor, "")
}

// childFloor is step 3 (design 4.4, ruling D1 variant (i)): an rc.Enqueue of a
// floored kind is admitted only when its floor is covered by the PARENT's
// admitted requirement, read from the parent run's recorded origin and actor
// (the child carries that actor; no option changes it):
//
//   - a relay-nudge parent: nothing (the nudge confers no parent credit);
//   - a route parent (route:<name>): the literal scopes of that arm's Req on the
//     PARENT's kind, never Start plus floor; an arm the parent's kind does not
//     declare (a stale definition after an upgrade) covers nothing (fail closed,
//     never the person-parent rule);
//   - a service-staged parent, or any parent whose actor is a module system
//     actor: the floor judged against that actor's module's system grants, as
//     step 4 (the stage's authority does not reach what it enqueues);
//   - a person's parent (user, API key, auth-off), whatever else its origin
//     says: the literal scopes of the parent's AllOf Perms.Start plus the
//     parent's own floor. An AnyOf Start contributes nothing; an implied scope
//     counts only if it is named.
//
// HEAD ran no per-child check at all, so this equals HEAD where the rows agree
// and is stricter where they do not.
func (e *executor) childFloor(d *def, floor rbac.Requirement, actor tasks.Actor, s starter) error {
	p := s.parent
	switch {
	case s.parentOrigin == recordedRelayNudge:
		return floorRefusal(d.kind, floor, firstScope(floor), actor, p.kind)
	case strings.HasPrefix(s.parentOrigin, recordedRoute):
		arm, ok := p.c.Perms.RouteStarts[strings.TrimPrefix(s.parentOrigin, recordedRoute)]
		if !ok {
			return floorRefusal(d.kind, floor, firstScope(floor), actor, p.kind)
		}
		return covered(d.kind, floor, literal(arm.Req), actor, p.kind)
	case strings.HasPrefix(s.parentOrigin, recordedService), actor.AuthMethod == systemMethod && actor.System != "":
		if actor.AuthMethod != systemMethod || actor.System == "" {
			return floorRefusal(d.kind, floor, firstScope(floor), actor, p.kind)
		}
		return judgeFloor(d.kind, floor, e.systemChecker(actor.System), actor, p.kind)
	}
	return covered(d.kind, floor, e.coverage(p), actor, p.kind)
}

// covered admits a child whose floor's every scope is in cover; Missing is the
// first that is not.
func covered(kind tasks.Kind, floor rbac.Requirement, cover []rbac.Permission, actor tasks.Actor, parent tasks.Kind) error {
	for _, need := range floor.Permissions() {
		if !slices.Contains(cover, need) {
			return floorRefusal(kind, floor, need, actor, parent)
		}
	}
	return nil
}

// literal is the scope set an AllOf requirement names; anything else (an AnyOf
// included) contributes nothing.
func literal(r rbac.Requirement) []rbac.Permission {
	if r.Kind() == rbac.KindAllOf {
		return r.Permissions()
	}
	return nil
}

// coverage is the literal scope set a person-started parent of kind p was
// admitted on: its AllOf Perms.Start and its own floor.
func (e *executor) coverage(p *def) []rbac.Permission {
	out := slices.Clone(literal(p.c.Perms.Start))
	if f, ok := e.floors[p.kind]; ok {
		out = append(out, f.Permissions()...)
	}
	return out
}

// judgeFloor is one Satisfies call of the floor against who. On a refusal,
// Missing is the first scope of the floor, in declared order, who does not
// satisfy on its own (the floor's first scope when each passes alone).
func judgeFloor(kind tasks.Kind, floor rbac.Requirement, who rbac.Checker, actor tasks.Actor, parent tasks.Kind) error {
	if who.Satisfies(floor) {
		return nil
	}
	missing := firstScope(floor)
	for _, p := range floor.Permissions() {
		if !who.Satisfies(rbac.Need(p)) {
			missing = p
			break
		}
	}
	return floorRefusal(kind, floor, missing, actor, parent)
}

func firstScope(r rbac.Requirement) rbac.Permission {
	if ps := r.Permissions(); len(ps) > 0 {
		return ps[0]
	}
	return ""
}

func floorRefusal(kind tasks.Kind, floor rbac.Requirement, missing rbac.Permission, actor tasks.Actor, parent tasks.Kind) error {
	return &tasks.StartCoRequirementError{
		Kind: kind, Need: floor, Missing: missing, Parent: parent,
		AuthOff: actor.AuthMethod == string(auth.MethodAuthDisabled),
	}
}

// checkFloors is New's defence in depth over Options.StartCoRequirements: the
// kernel has validated the table at P7 and passes floor rows of registered kinds
// only, so an entry that is zero, not AllOf over at least one scope, or names no
// definition is a wiring bug.
func checkFloors(floors map[tasks.Kind]rbac.Requirement, defs map[tasks.Kind]*def) error {
	for k, f := range floors {
		if f.Kind() != rbac.KindAllOf || len(f.Permissions()) == 0 {
			return fmt.Errorf("executor: start co-requirement of %s is %s, not AllOf over at least one scope", k, f)
		}
		if _, ok := defs[k]; !ok {
			return fmt.Errorf("executor: start co-requirement names %s, which no definition registers", k)
		}
	}
	return nil
}
