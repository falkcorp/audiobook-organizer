// file: core/internal/executor/origin.go
// guid: b2e6c9f4-1d37-4a85-9c0e-7f3a5d8b6e12

package executor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// A start's ORIGIN is what lets a kind's Perms.SystemStart apply: the system
// acting through a path the executor itself began, as opposed to a person, an
// API key or a module client acting. The origin is never read from a request.
// It lives in an unexported type, and the only values that carry one are the
// handles this file mints (ScheduleStager, OutboxRuns): the scheduler's, the
// relay's. The kernel hands each handle to its one consumer, so
//
//   - tasks.Executor.StartIn and tasks.Stager.StartIn as the kernel wires them
//     elsewhere start with NO origin and are judged on Perms.Start like any
//     other start (a StartRequest.Trigger, whatever it says, is only a label);
//   - a module holds a tasks.Client, whose Start has no origin either;
//   - an rc.Enqueue takes the origin of the RUN making it (attempt.Enqueue passes
//     the run's recorded origin), so a child of a person's run keeps the
//     person's authority and a child of a system-started run of the same module
//     is the system's.
//
// The minting functions are exported only because the kernel is another package
// of this module; core/internal/ keeps every other module out of reach,
// archtest.SystemStartMinterCallers pins which core files call them, and
// TestOriginIsUnreachableFromExportedSurface pins that no exported name of this
// package reaches an origin type.

// originKind says which executor path began a start.
type originKind uint8

const (
	originNone         originKind = iota // Client.Start, Executor.StartIn, Approve: no origin
	originSchedule                       // the scheduler's tick or window
	originOutbox                         // the outbox relay's dispatch of a ConsumeIntoTask consumer
	originService                        // a core service's stage of a kind its owner declared for it, from a core run
	originRelayNudge                     // the outbox relay's start of its own relay run (runsHandle.Start)
	originWindowMember                   // a member the scheduler starts from a window run that did not begin from the schedule
	originDebounce                       // the executor's own flush of the subjects a Debounce kind held (debounce.go): no handle is minted for it
	originRoute                          // a module's own route arm (Perms.RouteStarts), named on its own ModuleClient serving a request (routeOrigin)
)

// startOrigin is the unexported origin a minted handle stamps on its starts.
// service, declares and parentRun belong to originService only: the service's
// name, the service's own answer to "did this kind's owner declare it for me",
// and the core run the stage is made from.
type startOrigin struct {
	kind      originKind
	service   string
	declares  func(tasks.Kind) bool
	parentRun tasks.RunID
	// admitted belongs to originWindowMember only: the kinds the person who
	// started the window run was checked for (that run's RunRecord.WindowChecked).
	admitted []tasks.Kind
	// targets belongs to originOutbox only: the kinds a ConsumeIntoTask consumer
	// declared as its target, copied from the executor's bound set when the
	// handle was minted (OutboxRuns). The map is never written after that.
	targets map[tasks.Kind]struct{}
	// route belongs to originRoute only: the Perms.RouteStarts arm the start
	// was made through.
	route string
	// boot belongs to originService only: the kernel's step (3a) stage
	// (BootStager), made outside any run with parentRun bootParentRun.
	boot bool
}

// bootParentRun is what a boot stage records as the core run it was made
// from: Run step (3a) is the kernel's own, not a run.
const bootParentRun tasks.RunID = "boot"

// Recorded origins (tasks.RunRecord.Origin).
const (
	recordedSchedule = "schedule"
	recordedOutbox   = "outbox"
	// recordedRelayNudge is the origin of the relay run the nudge starts. It is
	// not a system origin (systemOrigin), takes no Perms.SystemStart, and is not
	// the outbox's: the relay run is not a consumer's dispatch.
	recordedRelayNudge = "relay-nudge"
	recordedChild      = "child:"   // + the parent run's ID
	recordedService    = "service:" // + the service's name, ":", and the core run that staged it
	// recordedWindowMember (+ the window run) is the origin of a member started
	// from a window run a person began. It is not a system origin: the person's
	// start of the window never made its members the schedule's.
	recordedWindowMember = "window-member:"
	// recordedDebounce is the origin of a run a Debounce flush started. It is not
	// a system origin (systemOrigin): the run's children are judged on Start like
	// a person's run's, so the authority the flush has to start the kind it holds
	// does not reach what that kind enqueues.
	recordedDebounce = "debounce"
	// recordedRoute (+ the arm name) is the origin of a start made through a
	// module's own route arm (Perms.RouteStarts, F5-18). It is not a system
	// origin: the run is a person's, judged on the arm's Req, and its children
	// are covered by that Req alone (childFloor).
	recordedRoute = "route:"
)

// recorded is the string stored in RunRecord.Origin for a start of this origin.
func (o startOrigin) recorded() string {
	switch o.kind {
	case originSchedule:
		return recordedSchedule
	case originOutbox:
		return recordedOutbox
	case originRelayNudge:
		return recordedRelayNudge
	case originWindowMember:
		return recordedWindowMember + string(o.parentRun)
	case originDebounce:
		return recordedDebounce
	case originService:
		return recordedService + o.service + ":" + string(o.parentRun)
	case originRoute:
		return recordedRoute + o.route
	}
	return ""
}

// systemOrigin reports whether a stored origin is one of the system's for an
// rc.Enqueue. A service-staged run (recordedService) is deliberately not: its
// children are judged on Start like a person's run's, so the authority a core
// service has to stage one declared kind does not reach what that kind enqueues.
func systemOrigin(rec string) bool {
	return rec == recordedSchedule || rec == recordedOutbox || strings.HasPrefix(rec, recordedChild)
}

// admitsSystemStart reports whether this start may take d's Perms.SystemStart
// exemption for actor: the kind carries the reason, the actor is the system
// actor of the kind's own module, and the start's origin is one of
//
//   - the scheduler's, for a kind that declares a Schedule;
//   - the relay's, for a kind in the declared ConsumeIntoTask target set the
//     handle was minted with (OutboxRuns). P7 checks every declared target's flag
//     and start rule, but a consumer's handler may call (*outbox.Tx).StartRun with
//     any registered kind, so the set, not the P7 check, is what keeps an outbox
//     start from taking the exemption for a kind no consumer declared;
//   - an rc.Enqueue by a run of the SAME module whose recorded origin is a system
//     origin (a child of a run the system started);
//   - a core service's stage (ServiceStager; the kernel's AI router stager is its one caller) from a run of core itself, of a kind
//     whose owner declared it for that service (the service's declares answers);
//   - the executor's own flush of a Debounce kind (originDebounce), for a kind
//     that declares Debounce: the held subjects were each admitted at their
//     arrival, and the run the flush starts is the system's;
//   - the arrival itself (no origin, no parent) of a Debounce kind, by the
//     module's own system actor, which the executor vouched for as that module's
//     ModuleClient: a Debounce start makes no run, and the flush that makes one
//     is the system's (owner item 35).
//
// Anything else, a person's or an API key's start of a flagged kind included,
// is judged on Perms.Start alone.
func (s starter) admitsSystemStart(d *def, actor tasks.Actor) bool {
	if d.c.Perms.SystemStart == "" || actor.AuthMethod != systemMethod || actor.System == "" || d.module != actor.System {
		return false
	}
	switch s.origin.kind {
	case originSchedule:
		return d.c.Schedule != nil
	case originOutbox:
		_, declared := s.origin.targets[d.kind]
		return declared
	case originService:
		return s.origin.declares != nil && s.origin.parentRun != "" && s.origin.declares(d.kind)
	case originDebounce:
		return d.c.Debounce != nil
	case originWindowMember:
		// A member of a window a person started, and only a member that person
		// was checked for at the window's start (permitWindow): the person holds
		// its Perms.Start, so the exemption stands in for the AuthRequired scope
		// the system actor cannot hold, no wider than the person's own start. A
		// kind without a Schedule is no member, and a run of this origin is no
		// system parent (systemOrigin), so what it enqueues is judged without the
		// flag.
		return d.c.Schedule != nil && slices.Contains(s.origin.admitted, d.kind)
	}
	if s.origin.kind == originNone && s.parent == nil && d.c.Debounce != nil {
		// The arrival of a Debounce kind by its own module's system actor: no
		// origin, no parent, and the checker is that module's own ModuleClient
		// (not merely vouched for: a plain StartIn has none, and a request that
		// states {system, books} reaches here with no checker). Only the kind's
		// own module gets here (d.module == actor.System above), and only a
		// Debounce kind: a start of any other flagged kind needs one of the
		// origins above.
		mc, ok := s.who.(moduleChecker)
		return ok && mc.module == actor.System
	}
	p := s.parent
	return p != nil && p.module == actor.System && systemOrigin(s.parentOrigin)
}

// recordOrigin is the RunRecord.Origin a start stages.
func (s starter) recordOrigin(actor tasks.Actor) string {
	if r := s.origin.recorded(); r != "" {
		return r
	}
	if s.parent != nil && actor.AuthMethod == systemMethod && systemOrigin(s.parentOrigin) {
		return recordedChild + string(s.parentRun)
	}
	return ""
}

// stagerHandle is the tasks.Stager a minted handle returns: StartIn stamps o on
// the start, WriteRuns is the executor's. It exposes nothing else, so a holder
// that asserts it to a wider interface reaches no more than these two.
type stagerHandle struct {
	e *executor
	o startOrigin
}

func (h stagerHandle) StartIn(ctx context.Context, b *storage.Batch, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	o := h.o
	if o.kind == originSchedule {
		// The scheduler starts a window's members from inside the window run. The
		// schedule origin passes to them only when that run itself began from the
		// schedule: a window a person started has members that are the person's
		// to start, not the schedule's, and their children must not read as the
		// system's. The run's context names it (set only by startAttempt); the
		// scheduler's own poll is made outside any run and keeps its origin.
		p, inRun := runOf(ctx)
		if req.Parent != "" && (!inRun || p.id != req.Parent) {
			// Fail closed. A start that names a parent is a window member start (the
			// scheduler's own poll names none), and what origin a member takes
			// depends on the window run the context names; with that run missing or
			// another run, the start would read as the poll and take the full
			// schedule origin, and a person-started window's member would be the
			// system's. A caller that holds this handle and names a parent it is
			// not running inside is refused instead.
			return tasks.RunRef{}, fmt.Errorf("%w: start %s: names parent run %q but the context names %s: a window member is started from inside its window run",
				tasks.ErrNotPermitted, kind, req.Parent, runLabel(p, inRun))
		}
		if inRun {
			if _, isWindow := tasks.WindowName(p.kind); !isWindow || p.origin != recordedSchedule {
				o = startOrigin{kind: originWindowMember, parentRun: p.id}
				if isWindow {
					// The members a person was checked for at the window's start.
					// A window record written before the field existed (or one
					// whose start recorded none) leaves it empty: its members
					// take no exemption.
					o.admitted = p.windowChecked
				}
			}
		}
	}
	if o.kind == originService && o.boot {
		// The kernel's boot stage (BootStager): made at Run step (3a), outside
		// any run, by the kernel alone. Its origin stands as minted.
		return h.e.startIn(ctx, b, kind, req, o)
	}
	if o.kind == originService {
		// A service's stage carries its origin only when it is made from a run of
		// core itself: the run's context names it, and only the executor puts that
		// there (an unexported key). A stage made outside any run, or from a
		// module's own run, has no origin and is judged on Perms.Start alone.
		if p, ok := runOf(ctx); ok && p.module == coreModule {
			o.parentRun = p.id
		} else {
			o = startOrigin{}
		}
	}
	return h.e.startIn(ctx, b, kind, req, o)
}

// runLabel names the run a context carries, for a refusal's message.
func runLabel(p runInfo, inRun bool) string {
	if !inRun {
		return "no run"
	}
	return "run " + string(p.id)
}

// runKey is the context key under which an attempt's context carries which run
// it is. It is unexported and set only by startAttempt.
type runKey struct{}

// runInfo is the run an attempt's context names.
type runInfo struct {
	id     tasks.RunID
	module string
	kind   tasks.Kind
	origin string // the run's recorded origin (RunRecord.Origin)
	// windowChecked is the run's RunRecord.WindowChecked (a window a caller started).
	windowChecked []tasks.Kind
	// childrenChecked is the run's RunRecord.ChildrenChecked (a run a person started).
	childrenChecked []tasks.Kind
	// grants is the run's RunRecord.Grants (a child inherits it).
	grants string
}

func runOf(ctx context.Context) (runInfo, bool) {
	r, ok := ctx.Value(runKey{}).(runInfo)
	return r, ok
}

func (h stagerHandle) WriteRuns(ctx context.Context, open func() *storage.Batch, stage func(ctx context.Context, b *storage.Batch) error) error {
	return h.e.WriteRuns(ctx, open, stage)
}

// runsHandle is stagerHandle plus Client.Start, the shape the outbox's Runs
// interface asks for. Its Start is bound, at mint, to the one kind the relay
// nudges: it stamps a system actor, so a handle that started any kind it was
// handed would be a system-actor start of any kind.
type runsHandle struct {
	stagerHandle
	relay tasks.Kind
}

func (h runsHandle) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	// The relay's nudge: the system actor of the kind's module (the relay is a
	// kind of core), with an origin of its own that grants nothing past a start
	// the actor could make anyway. It is not the outbox origin, so the relay run
	// is never read as a system parent and takes no Perms.SystemStart. The handle
	// starts only the relay kind it was minted for.
	if kind != h.relay {
		return tasks.RunRef{}, fmt.Errorf("%w: start %s: the outbox handle starts only %s", tasks.ErrNotPermitted, kind, h.relay)
	}
	req.Actor = tasks.Actor{AuthMethod: systemMethod, System: kind.Module()}
	return h.e.startAs(ctx, kind, req, starter{origin: startOrigin{kind: originRelayNudge}})
}

// Runs is what OutboxRuns returns: the relay's handle (outbox.Runs).
type Runs interface {
	StartIn(ctx context.Context, b *storage.Batch, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error)
	WriteRuns(ctx context.Context, open func() *storage.Batch, stage func(ctx context.Context, b *storage.Batch) error) error
	Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error)
}

func executorOf(x tasks.Executor) (*executor, error) {
	e, ok := x.(*executor)
	if !ok {
		return nil, fmt.Errorf("executor: %T is not this package's executor", x)
	}
	return e, nil
}

// ScheduleStager returns the handle the scheduler starts through: its starts
// carry the schedule origin. The kernel is its one caller.
func ScheduleStager(x tasks.Executor) (tasks.Stager, error) {
	e, err := executorOf(x)
	if err != nil {
		return nil, err
	}
	return stagerHandle{e: e, o: startOrigin{kind: originSchedule}}, nil
}

// BindOutboxTargets hands the executor the ConsumeIntoTask target set the kernel
// froze at P7 (outbox.Outbox.TaskConsumers' kinds), once, before OutboxRuns mints
// the relay's handle: the outbox origin then lets a start take a kind's
// Perms.SystemStart only for a kind in the set. The kernel is its one caller
// (archtest.OutboxTargetBinders); a module never reaches it, and the guard
// archtest.SystemStartMinterCallers does not list it because it mints nothing.
//
// The set is fixed at boot. A nil targets is refused (an empty, non-nil slice is
// an app with no task consumers), and so is a second call: a set that could be
// replaced after the handle was minted would be a way to widen the origin. The
// slice is copied, so the caller cannot change the set afterwards.
func BindOutboxTargets(x tasks.Executor, targets []tasks.Kind) error {
	e, err := executorOf(x)
	if err != nil {
		return err
	}
	if targets == nil {
		return errors.New("executor: BindOutboxTargets needs the declared target set (an empty non-nil slice when no consumer starts a run)")
	}
	set := make(map[tasks.Kind]struct{}, len(targets))
	for _, k := range targets {
		set[k] = struct{}{}
	}
	if !e.outboxTargets.CompareAndSwap(nil, &set) {
		return errors.New("executor: the outbox target set is already bound: it is fixed at boot")
	}
	return nil
}

// OutboxRuns returns the handle the outbox relay binds (outbox.Outbox.BindRuns):
// its StartIn carries the outbox origin and its Start starts only relay, the one
// kind the relay nudges (outbox.RelayKind), as the system actor of that kind's
// module. The kernel is its one caller. It copies the target set
// BindOutboxTargets bound, so the origin admits exactly those kinds past a
// kind's Start; with no set bound it returns an error, never a handle that
// admits any kind, so a kernel that mints before it binds fails closed.
func OutboxRuns(x tasks.Executor, relay tasks.Kind) (Runs, error) {
	e, err := executorOf(x)
	if err != nil {
		return nil, err
	}
	if relay == "" {
		return nil, errors.New("executor: an outbox handle needs the relay kind it starts")
	}
	bound := e.outboxTargets.Load()
	if bound == nil {
		return nil, errors.New("executor: an outbox handle needs the declared target set: call BindOutboxTargets after P7's freeze and before OutboxRuns")
	}
	return runsHandle{stagerHandle{e: e, o: startOrigin{kind: originOutbox, targets: maps.Clone(*bound)}}, relay}, nil
}

// CheckOrigin names an origin for CheckSystemStart. It only SELECTS which rule
// to evaluate; no value of it starts anything.
type CheckOrigin uint8

const (
	CheckSchedule CheckOrigin = iota + 1 // the scheduler's tick
	CheckOutbox                          // the relay's dispatch of a consumer
	CheckEnqueue                         // an rc.Enqueue by a system-started run of the same module
	CheckDebounce                        // the executor's flush of a Debounce kind's held subjects
)

func (c CheckOrigin) String() string {
	switch c {
	case CheckSchedule:
		return "schedule"
	case CheckOutbox:
		return "outbox"
	case CheckEnqueue:
		return "enqueue"
	case CheckDebounce:
		return "debounce"
	}
	return fmt.Sprintf("CheckOrigin(%d)", uint8(c))
}

// CheckSystemStart reports whether module's system actor may start kind from
// the origin, the question the kernel asks at P7 of every declared target: nil
// when the executor's real start rule (permitStart, the one StartIn and
// rc.Enqueue apply) would pass, else the refusal it would return (wrapping
// ErrUnknownKind for an unregistered kind, tasks.ErrNotPermitted for a refused start).
// x not built by this package is an error, never a pass.
func CheckSystemStart(x tasks.Executor, module string, kind tasks.Kind, from CheckOrigin) error {
	e, err := executorOf(x)
	if err != nil {
		return fmt.Errorf("cannot check the %s start of %s: %w", from, kind, err)
	}
	d, ok := e.defs[kind]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	actor := tasks.Actor{AuthMethod: systemMethod, System: module}
	var s starter
	switch from {
	case CheckSchedule:
		s.origin = startOrigin{kind: originSchedule}
	case CheckOutbox:
		// The kernel asks this of each declared target, so the kind is in the
		// target set by construction; what is asked is its flag and reach.
		s.origin = startOrigin{kind: originOutbox, targets: map[tasks.Kind]struct{}{kind: {}}}
	case CheckEnqueue:
		// The rule asked here is the flag's and the reach's, not whether some run
		// declares the kind: the parent stands for a system-started run of module
		// that does declare it (the declaration is checked at registration).
		s.parent = &def{module: module, c: tasks.Common{Enqueues: []tasks.Kind{kind}}}
		s.parentOrigin = recordedSchedule
	case CheckDebounce:
		// The flush of a kind that holds subjects: asked of the kind itself, as
		// its own module's system actor, from the executor's flush origin.
		s.origin = startOrigin{kind: originDebounce}
	default:
		return fmt.Errorf("executor: unknown origin %s", from)
	}
	return e.permitStart(d, actor, s)
}

// CheckChildStart is the question the kernel asks at P7 of every kind a
// system-started run declares in Common.Enqueues: nil when a run of parent that
// the system started (recorded origin schedule, the actor its module's system
// actor) could rc.Enqueue kind under the executor's real start rule (permitStart
// with the parent's own definition, so the declaration limit, the module reach
// and kind's SystemStart are all asked), else the refusal the enqueue would
// return. Unlike CheckSystemStart's CheckEnqueue it names the real parent, so a
// pair the parent does not declare is refused too.
func CheckChildStart(x tasks.Executor, parent, kind tasks.Kind) error {
	e, err := executorOf(x)
	if err != nil {
		return fmt.Errorf("cannot check the enqueue of %s by %s: %w", kind, parent, err)
	}
	p, ok := e.defs[parent]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKind, parent)
	}
	d, ok := e.defs[kind]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	actor := tasks.Actor{AuthMethod: systemMethod, System: p.module}
	return e.permitStart(d, actor, starter{parent: p, parentOrigin: recordedSchedule})
}

// CheckServiceStart is CheckSystemStart for a core service's stage: nil when the
// start rule would admit the service's stage of kind (the kind's owner's system
// actor, from the service origin, with declares naming it), else the refusal
// StartIn would give. The kernel asks it at P7 of every kind a service declares.
func CheckServiceStart(x tasks.Executor, service string, declares func(tasks.Kind) bool, kind tasks.Kind) error {
	e, err := executorOf(x)
	if err != nil {
		return fmt.Errorf("cannot check the %s service's stage of %s: %w", service, kind, err)
	}
	d, ok := e.defs[kind]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	actor := tasks.Actor{AuthMethod: systemMethod, System: kind.Module()}
	// parentRun is a stand-in for the core run a real stage is made from: the
	// rule only asks that there is one.
	s := starter{origin: startOrigin{kind: originService, service: service, declares: declares, parentRun: "check"}}
	return e.permitStart(d, actor, s)
}

// BootStager returns the handle the kernel's Run step (3a) starts the
// derived-index rebuilds through (05-storage §5S.3.9, 06 §6.5.2): a core
// service named service whose stage is made outside any run, because step
// (3a) is the kernel's boot, not a run. It is admitted past Start on exactly
// the rule of ServiceStager's stage (the kind carries Perms.SystemStart, the
// actor is the kind's own module's system actor, declares(kind)), with the run
// recorded as staged by service from the boot. The kernel is its one caller;
// declares is the set of build kinds the enabled modules registered for their
// derived indexes and the core rebuild kind.
func BootStager(x tasks.Executor, service string, declares func(tasks.Kind) bool) (tasks.Stager, error) {
	e, err := executorOf(x)
	if err != nil {
		return nil, err
	}
	if service == "" || strings.Contains(service, ":") {
		return nil, fmt.Errorf("executor: a boot stager needs a name without ':', got %q", service)
	}
	if declares == nil {
		return nil, fmt.Errorf("executor: boot service %s: a stager needs the service's declaration", service)
	}
	return stagerHandle{e: e, o: startOrigin{kind: originService, service: service, declares: declares, parentRun: bootParentRun, boot: true}}, nil
}

// ServiceStager returns the handle a core service stages module runs through:
// the one place a service's stage carries an origin. service names the service
// (it is recorded on the run), and declares is the service's own answer to "did
// the kind's owner declare it for me" (for the AI batch poll, the catalog's apply
// kinds). A stage is admitted past Start only when ALL hold: the kind carries
// Perms.SystemStart; the actor is the system actor of the kind's own module
// (startIn stamps it); declares(kind); and the stage is made from a run of core
// itself (the poll's). The kernel is its one caller.
func ServiceStager(x tasks.Executor, service string, declares func(tasks.Kind) bool) (tasks.Stager, error) {
	e, err := executorOf(x)
	if err != nil {
		return nil, err
	}
	if service == "" || strings.Contains(service, ":") {
		return nil, fmt.Errorf("executor: a service stager needs a name without ':', got %q", service)
	}
	if declares == nil {
		return nil, fmt.Errorf("executor: service %s: a stager needs the service's declaration", service)
	}
	return stagerHandle{e: e, o: startOrigin{kind: originService, service: service, declares: declares}}, nil
}
