// file: core/internal/executor/errors.go
// version: 1.4.0
// guid: ee118157-68ed-4213-be77-f44028207038
// last-edited: 2026-12-06

package executor

import (
	"errors"

	"github.com/falkcorp/mediacore/tasks"
)

// The executor's own refusals. They live here, not in core/tasks, until the
// HTTP mapping (F2-05: 404 tasks.unknown_kind, 403 tasks.actor_not_permitted,
// 409 tasks.held) and the kernel start rule (F2-16) need them in the SDK;
// seams.d/F2-03.md names them as that seam.
var (
	// ErrUnknownKind: a start, or a stored run, names a kind no definition
	// registered (5T.5: 404 tasks.unknown_kind; there are no aliases, D10).
	ErrUnknownKind = errors.New("executor: unknown task kind")
	// ErrHeld: a mutation of a run whose module is disabled (5T.3.11: 409
	// tasks.held). Held runs are read-only while the process runs.
	ErrHeld = errors.New("executor: the run's module is disabled; the run is held and read-only")
	// ErrNotPermitted: the stamped actor may not start, cancel, decide or
	// pause; a body's child start is outside its module's reach or an option
	// restamps the child (403; tasks.actor_not_permitted for a module system
	// actor). It is tasks.ErrNotPermitted, so a module that starts through a
	// tasks.Client can tell a refusal from a failure (F5-18: HEAD's routes
	// answer 403, not 500, when core refuses the start they forward).
	ErrNotPermitted = tasks.ErrNotPermitted
	// ErrIdempotencyConflict: a start names an idempotency key another principal
	// (or the same actor under other grants) first used within the key's TTL. The
	// first principal's run is never handed to this one, and nothing is started
	// (409 tasks.idempotency_conflict).
	ErrIdempotencyConflict = errors.New("executor: the idempotency key was first used by another principal")
	// ErrPlanRequired: a Live start of a kind whose Approval.PlanRequired is
	// set names no plan_ref, or a Fixer apply run names none (it applies
	// nothing).
	ErrPlanRequired = errors.New("executor: a live start of this kind must name a preview plan run")
	// ErrInvalidPriority: a start names a priority past PrioritySystem, or
	// PrioritySystem on a module kind (core-only, tasks.PrioritySystem).
	ErrInvalidPriority = errors.New("executor: priority out of range or reserved for core kinds")
	// ErrPlanInvalid: plan_ref does not name a succeeded Preview run of the
	// same kind.
	ErrPlanInvalid = errors.New("executor: plan_ref does not name a succeeded preview run of this kind")
	// ErrPlanTooOld: the plan finished longer ago than Approval.MaxPlanAge.
	ErrPlanTooOld = errors.New("executor: the plan is older than the kind's maximum plan age")
	// ErrApprovalRequired: a start names a plan_ref without coming through
	// Approve; a plan's apply run starts only there.
	ErrApprovalRequired = errors.New("executor: a run of a plan starts only through Approve")
	// ErrPlanRejected: Approve of a plan that was rejected, or an apply run
	// of one.
	ErrPlanRejected = errors.New("executor: the plan was rejected")
	// ErrPlanDecided: approve or reject of a plan that was already approved.
	// A plan is decided once (a rejected one gives ErrPlanRejected).
	ErrPlanDecided = errors.New("executor: the plan was already approved")
	// ErrNoApproval: a Live run that names a plan has no approval record of
	// that plan, or the plan carries no approval; it applies nothing (fail
	// closed).
	ErrNoApproval = errors.New("executor: no approval recorded for this plan run; nothing applied")
	// ErrReservedCheckpoint: a checkpoint name in the executor's reserved
	// "core." namespace.
	ErrReservedCheckpoint = errors.New("executor: checkpoint names starting with core. are reserved")
	// ErrRowNotInPlan: Approve names a row the plan does not hold.
	ErrRowNotInPlan = errors.New("executor: approved row is not in the plan")
	// ErrAwaitSelfBlocked: rc.Await on a queued child that can never start
	// while the awaiting run is running, because its ConcurrencyKey equals the
	// run's, its write set overlaps the run's, or its NotWhile names the run's
	// kind. Waiting would hold the run until its Timeout.
	ErrAwaitSelfBlocked = errors.New("executor: awaited child cannot start while the awaiting run runs")
	// ErrNotAwaitingDecision: Decide on a run that is not awaiting_decision.
	ErrNotAwaitingDecision = errors.New("executor: run is not awaiting a decision")
	// ErrNotFinishable: Decide(DecideFinish) on a run whose kind is neither a
	// Batch nor a Fixer, the only shapes with a ledger and a Finish (or
	// AfterApply) to run over it (HEAD: Registry.CanFinishWithoutResuming,
	// registry/finish.go; 409 tasks.not_finishable).
	ErrNotFinishable = errors.New("executor: the run's kind cannot be finished without resuming")
	// ErrLaneNotDeclared: Lane names a lane the definition does not declare
	// in Common.Lanes, or one no Options.Lanes entry registers.
	ErrLaneNotDeclared = errors.New("executor: lane not declared")
	// ErrNoLaneCapacity: the lane has no capacity and the work may run
	// in-process instead (Lane.NoLocalFallback is false); with
	// NoLocalFallback the lease waits instead (5T.5).
	ErrNoLaneCapacity = errors.New("executor: lane has no capacity; run in-process")
	// ErrDirtySource: a Batch source built with tasks.DirtySet. The
	// dirty-set store it drains is not built yet (a later row); the run
	// fails closed rather than draining nothing.
	ErrDirtySource = errors.New("executor: DirtySet sources are not supported yet")
	// ErrAlreadyRunning: Run called twice.
	ErrAlreadyRunning = errors.New("executor: Run called twice")
	// ErrShuttingDown: a dispatch-side call after Shutdown began.
	ErrShuttingDown = errors.New("executor: shutting down")
)
