// file: core/tasks/corequirement.go
// version: 1.0.0
// guid: 4c1e8a52-7d93-4f06-b2e8-9a5d3c7f1e40
// last-edited: 2026-12-06

package tasks

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/falkcorp/mediacore/rbac"
)

// StartCoRequirement is one row of the app's task-start co-requirement table
// (app.Options.TaskStartCoRequirements; design task-start-app-corequirement
// v1.5.1, option (c)). Exactly one of Need and None is set.
//
// Need is the kind's FLOOR: an AllOf of app scopes a fresh start must hold on
// top of the kind's Perms.Start. It lives outside Permissions on purpose, so
// cancel, decide, approve's decision half and a module system actor's grants
// (which read Perms) never see it, and it is judged with its own Satisfies
// call, never merged into Start's AllOf (merging would let the auth-disabled
// checker drop an AuthRequired member and widen).
//
// None is the reviewed reason a kind has no floor. Every registered kind has a
// row (completeness, checked at P7), so a new kind cannot forget the question.
type StartCoRequirement struct {
	Kind Kind
	Need rbac.Requirement
	None string
}

// P7 sentinels for the table, one per refused shape (design 3.4).
var (
	// ErrStartCoRequirementKind is a row naming a kind that is not known (not
	// registered, in no manifest's TaskLedger, not one of core's own kinds), or
	// naming a core.window.<name> kind, whose row core owns.
	ErrStartCoRequirementKind = errors.New("tasks: start co-requirement names no known kind")
	// ErrStartCoRequirementDuplicate is two rows for one kind.
	ErrStartCoRequirementDuplicate = errors.New("tasks: start co-requirement declared twice")
	// ErrStartCoRequirementShape is a row with both or neither of Need and None,
	// or a Need that is not AllOf over at least one scope.
	ErrStartCoRequirementShape = errors.New("tasks: start co-requirement has a bad shape")
	// ErrStartCoRequirementScope is a Need naming Public, AnyAuthenticated,
	// core:admin or a scope of a namespace core owns: a floor is the app's.
	ErrStartCoRequirementScope = errors.New("tasks: start co-requirement names a scope core owns")
	// ErrStartCoRequirementUnregistered is a scope the catalog does not declare,
	// or no catalog to check against.
	ErrStartCoRequirementUnregistered = errors.New("tasks: start co-requirement names a scope the catalog has not registered")
	// ErrStartCoRequirementRestricted is a scope the catalog flags Sensitive or
	// Confining.
	ErrStartCoRequirementRestricted = errors.New("tasks: start co-requirement names a Sensitive or Confining scope")
	// ErrStartCoRequirementMissing is a registered kind with no row. A nil table
	// is an empty one, so an app that registers kinds and declares no table
	// fails here naming every kind.
	ErrStartCoRequirementMissing = errors.New("tasks: registered kind has no start co-requirement row")
	// ErrStartCoRequirementSchedule is a floored kind that declares a Schedule:
	// a core:tasks.manage holder could otherwise run it on a timer as the system
	// actor, and a window could include it.
	ErrStartCoRequirementSchedule = errors.New("tasks: floored kind declares a Schedule")
)

// StartCoRequirementError is a start refused because the app's floor for the
// kind is not held. It unwraps to ErrNotPermitted. Missing is the first scope
// of the floor, in declared order, that the judged principal lacks (or, when
// no principal can be judged, the floor's first scope). AuthOff is set when
// the actor is the auth-disabled principal, so the HTTP answer can say an
// interactive sign-in is needed instead of naming a scope.
type StartCoRequirementError struct {
	Kind    Kind
	Need    rbac.Requirement
	Missing rbac.Permission
	AuthOff bool
	// Parent is, for an rc.Enqueue refusal, the kind of the run that made the
	// enqueue (the refused child is Kind); empty for any other start.
	Parent Kind
}

func (e *StartCoRequirementError) Error() string {
	if e.Parent != "" {
		return fmt.Sprintf("start %s (enqueued by %s): the app's start co-requirement %s is not covered by the run that enqueued it (missing %s)", e.Kind, e.Parent, e.Need, e.Missing)
	}
	return fmt.Sprintf("start %s: the app's start co-requirement %s is not held (missing %s)", e.Kind, e.Need, e.Missing)
}

func (e *StartCoRequirementError) Unwrap() error { return ErrNotPermitted }

// WindowCoRequirementReason is the built-in reason a core.window.<name> kind has
// no row: its start is judged on core:tasks.manage plus every member's Start and
// floor (the executor's window rule), and members cannot carry a floor.
const WindowCoRequirementReason = "core.window kinds: the window's start is judged on every member's start requirement and floor"

// CheckStartCoRequirements is P7's pure check of the table (design 3.4, rows
// 1-11). known reports a kind a row may name; registered is every registered
// kind (completeness); scheduled reports a registered kind that declares a
// Schedule; cat is the live scope catalog. Every problem is returned, none
// stops the others. The kernel and coretest judge rows through this one
// function.
func CheckStartCoRequirements(rows []StartCoRequirement, known func(Kind) bool, registered []Kind, scheduled func(Kind) bool, cat *rbac.Catalog) []error {
	var errs []error
	seen := make(map[Kind]bool, len(rows))
	for _, r := range rows {
		label := string(r.Kind)
		if _, err := ParseKind(label); err != nil {
			errs = append(errs, fmt.Errorf("%w: %q: %v", ErrStartCoRequirementKind, label, err))
			continue
		}
		if _, ok := WindowName(r.Kind); ok {
			errs = append(errs, fmt.Errorf("%w: %s is a window kind; core owns its row (%s)", ErrStartCoRequirementKind, r.Kind, WindowCoRequirementReason))
			continue
		}
		if known == nil || !known(r.Kind) {
			errs = append(errs, fmt.Errorf("%w: %s is neither registered, in a manifest's TaskLedger, nor one of core's kinds", ErrStartCoRequirementKind, r.Kind))
		}
		if seen[r.Kind] {
			errs = append(errs, fmt.Errorf("%w: %s", ErrStartCoRequirementDuplicate, r.Kind))
			continue
		}
		seen[r.Kind] = true
		hasNeed, hasNone := !r.Need.IsZero(), strings.TrimSpace(r.None) != ""
		if hasNeed == hasNone {
			errs = append(errs, fmt.Errorf("%w: %s sets %s; exactly one of Need and None is set", ErrStartCoRequirementShape, r.Kind, bothOrNeither(hasNeed)))
			continue
		}
		if !hasNeed {
			continue
		}
		errs = append(errs, CheckStartFloor(label, r.Need, cat)...)
		if scheduled != nil && scheduled(r.Kind) {
			errs = append(errs, fmt.Errorf("%w: %s has floor %s and a Schedule", ErrStartCoRequirementSchedule, r.Kind, r.Need))
		}
	}
	var missing []string
	for _, k := range registered {
		if _, ok := WindowName(k); ok || seen[k] {
			continue
		}
		missing = append(missing, string(k))
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		missing = slices.Compact(missing)
		errs = append(errs, fmt.Errorf("%w: %d kind(s): %s", ErrStartCoRequirementMissing, len(missing), strings.Join(missing, ", ")))
	}
	return errs
}

// CheckStartFloor judges one floor's shape and scopes (design 3.4 rows 5-8):
// AllOf over at least one scope, no Public/AnyAuthenticated, no core:admin or
// core-owned namespace, every scope declared by cat and neither Sensitive nor
// Confining. label names the row in the errors.
func CheckStartFloor(label string, need rbac.Requirement, cat *rbac.Catalog) []error {
	switch need.Kind() {
	case rbac.KindAllOf:
		if len(need.Permissions()) == 0 {
			return []error{fmt.Errorf("%w: %s: floor %s names no scope", ErrStartCoRequirementShape, label, need)}
		}
	case rbac.KindPublic, rbac.KindAuthenticated:
		return []error{fmt.Errorf("%w: %s: floor %s is not a scope", ErrStartCoRequirementScope, label, need)}
	default:
		return []error{fmt.Errorf("%w: %s: floor %s is not AllOf", ErrStartCoRequirementShape, label, need)}
	}
	var errs []error
	reserved := rbac.ReservedNamespaces()
	for _, p := range need.Permissions() {
		if p == rbac.CoreAdmin || slices.Contains(reserved, p.Namespace()) {
			errs = append(errs, fmt.Errorf("%w: %s: floor names %s", ErrStartCoRequirementScope, label, p))
			continue
		}
		if cat == nil {
			errs = append(errs, fmt.Errorf("%w: %s: floor names %s and there is no catalog to check it against", ErrStartCoRequirementUnregistered, label, p))
		} else if spec, ok := cat.Lookup(p); !ok {
			errs = append(errs, fmt.Errorf("%w: %s: floor names %s", ErrStartCoRequirementUnregistered, label, p))
		} else if spec.Sensitive || spec.Confining {
			errs = append(errs, fmt.Errorf("%w: %s: floor names %s", ErrStartCoRequirementRestricted, label, p))
		}
	}
	return errs
}

func bothOrNeither(both bool) string {
	if both {
		return "both"
	}
	return "neither"
}
