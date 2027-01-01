// file: core/tasks/definition.go
// guid: 91c4b2c9-bbf5-484e-b81c-2622f4951d42

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/rbac"
)

// Definition is opaque; build it with Task, Batch or Fixer.
// Constructors never panic: problems are collected and reported by
// module.Registrar at registration, which fails app.New (fail-closed).
type Definition interface {
	Kind() Kind
	Shape() Shape
	spec() *spec // unexported: only package tasks implements Definition
}

// Common is the field set every shape shares.
type Common struct {
	Title string // required
	Help  string // 1-3 sentences; archtest warns when empty

	Effects Effects      // required: ReadOnly(...) or Writes(...)
	Perms   Permissions  // required: Perms.Start at least
	Resume  ResumePolicy // required (A2): zero value refused

	Cancel          CancelContract // zero = shape default (5T.3.6)
	ConcurrencyKey  Key            // zero = Key(Kind)
	PreviewKey      Key            // Effects.PreviewReads only: a Preview run's key in place of ConcurrencyKey; zero = Key(Kind)+".preview" (see PreviewKeyOf)
	NotWhile        []Kind         // v2 DependsOn: must not be running
	Enqueues        []Kind         // the kinds a run of this one may rc.Enqueue as children when the system started it (see below)
	Priority        Priority       // zero = PriorityNormal
	Timeout         time.Duration  // per attempt; 0 = shape default; > 24h refused
	ProgressTimeout time.Duration  // watchdog gap; 0 = derived (5T.3.6)
	Schedule        *Schedule      // the ONE timer declaration (5T.3.8); modules use ScheduleFromConfig
	Approval        *Approval      // required for ShapeFixer
	Ready           []ReadySignal  // readiness to wait for before dispatch; nil = {SignalStorage}; ReadySignal = health.ComponentID (5T.4)
	Lanes           []LaneID       // lanes items may be handed to (5T.3.9)
	Subjects        SubjectsFunc   // optional per-run write set (5T.3.4)
	Dedupe          DedupePolicy   // queued-run dedupe/merge (v2 DedupeQueuedRuns/MergeQueuedParams)
	Debounce        *Debounce      // v2 Batchable/BatchWindow/BatchMaxWait
	Yields          bool           // may be quiesced by a stand-down (requires ResumeContinue), 5T.3.7
	Notify          Notify
	// Background marks an always-on core loop (core.outbox.relay): plumbing,
	// not a job. Its runs are left out of the run list, the timeline and the
	// counts a person reads (Client.Runs, Timeline, VisibleCounts) unless the
	// query names the kind, and cancelling or discarding one also needs
	// core:system.manage (an admin troubleshooting it); the kernel's own
	// CancelAs is not limited. GET /runs/{id} still answers, so a run id from a
	// log line stays readable. Core-only: the kernel refuses it on a module
	// kind (owner, 2026-12-16).
	Background bool
	// Guaranteed marks a run that everything else makes room for (the nightly
	// backup): while one runs, no other run is started and the items of the
	// running ones park at the pause gate, as under the operator pause. It waits
	// for nobody: a run that never reaches a gate keeps running beside it and is
	// named in the log. Runs of PrioritySystem, runs a signed-in person started
	// (what someone does by hand always goes through; an API key is automatic) and
	// runs of the executor's RunWhilePaused kinds pass. The hold lives in memory and belongs
	// to the running attempt, so a crash can not leave the executor held; the
	// operator's own pause is separate and outlives it. Core-only.
	Guaranteed bool
	// Enqueues declares what a run of this kind may rc.Enqueue when the system
	// itself started that run (the scheduler's tick, the outbox relay's dispatch,
	// or a child of such a run). A run a person or an API key started is not
	// limited by the system's authority, but the declaration still carries the
	// person's: at the person's start the executor checks every declared kind,
	// and the kinds those declare in turn, against that person's own checker and
	// records the ones they hold (RunRecord.ChildrenChecked). Only a kind listed
	// there, declared by the run enqueueing it, skips the module system actor's
	// start requirement (which holds no AuthRequired scope); any other child is
	// judged by the module's reach alone.
	//
	// The limit exists because a child of a system-started run of the same module
	// takes the system's authority (Permissions.SystemStart applies to it), so a
	// body that could enqueue any kind of its module could reach every flagged
	// kind the module owns. A kind with no Enqueues enqueues nothing under the
	// system's authority: such an rc.Enqueue is refused, and the refusal names
	// this field. Declare exactly the kinds the body enqueues. Registration
	// refuses a target that is not registered, and one that is neither a kind of
	// the declaring module nor listed in its manifest's TaskStarts.
	//
	// There is no alias field (D10): a Kind is the one name its runs, clocks
	// and Requires stamps are stored and labelled under. A rename is a data
	// migration of the owner's that rewrites the stored kind (5T.8.3).
}

// MaxTimeout caps Common.Timeout (5T.3.6). Name coined by F2-01.
const MaxTimeout = 24 * time.Hour

// DedupePolicy decides whether a start folds into an existing run of the same
// kind instead of inserting a new one: HEAD's DedupeQueuedRuns,
// DedupeSameActorOnly and MergeQueuedParams (the v2 registry's
// types.go:99-125). The zero value is HEAD's default: a start folds into a
// queued or running run of the kind whose params are byte-identical. A start
// that folds inserts nothing and returns the existing run's RunRef.
type DedupePolicy struct {
	AnyParams     bool // fold regardless of params (v2 DedupeQueuedRuns)
	SameActorOnly bool // fold only into a run of the same actor and permission set (v2 DedupeSameActorOnly)
	// Key, when set, replaces the params rule: a start folds only into a QUEUED
	// run whose Key(params) is equal (for example a job ID, 05-ai's batch
	// apply); a running run is never folded into, so a start made while it runs
	// queues behind it under the dispatch conflict rule. "" from Key = never fold.
	Key func(params json.RawMessage) (string, error)
	// Merge may union an incoming start into an existing QUEUED run (v2
	// MergeQueuedParams); never called for a running or claimed run.
	Merge func(existing, incoming json.RawMessage) (json.RawMessage, bool, error)
}

// Priority orders dispatch.
type Priority uint8

const (
	PriorityLow Priority = iota + 1
	PriorityNormal
	PriorityHigh
	// PrioritySystem is core-only (kernel refuses it on module kinds). Such
	// runs dispatch on core.tasks.system_workers reserved workers, so core
	// plumbing (outbox relay, scheduler window runs, updater) is never starved
	// by a saturated executor.
	PrioritySystem
)

// Debounce collects starts of a kind for a window and enqueues one run for
// them (v2 Batchable, BatchWindow, BatchMaxWait: the window restarts on each
// arrival but the first flush never waits past MaxWait). Field names coined
// by F2-01.
type Debounce struct {
	Window  time.Duration // 0 = DefaultDebounceWindow
	MaxWait time.Duration // 0 = DefaultDebounceMaxWait; never below Window

	// Requires, when set, is what each held subject must satisfy before it is
	// put into a run (F5-18). The flush asks it per subject, only once the
	// kind's Ready signals are up, and holds a subject it reports Waiting. Nil:
	// every held subject is ready when the window ends.
	Requires *SubjectRequirement

	// Recheck is how often held subjects that were not ready are asked again.
	// 0 = the window, the v2 cadence. Never negative.
	Recheck time.Duration

	// MaxSubjects caps the subjects one flushed run carries: a flush with more
	// ready subjects enqueues several runs, in the same batch. Every progress
	// tick and transition of a run rewrites its whole record, params included,
	// so an unbounded subject list makes each write grow with the run.
	// 0 = DefaultDebounceMaxSubjects. Never negative. A flush works in batches
	// of at most one dispatch pass (1000 subjects), so a value above that has
	// no further effect.
	MaxSubjects int

	// ParseSubjects, when set, reads the subjects out of the params of a start of
	// this kind, for a kind whose params are not tasks.DebounceParams: an
	// arrival, and an imported waiting run the boot moves into the hold, are read
	// through it. Nil: the params are tasks.DebounceParams. It is not
	// Common.Subjects, which narrows a run's WRITE set to the refs it returns: a
	// run that reads and writes beyond the subjects it was asked about (a dedup
	// check that auto-merges another book) must keep its declared write set.
	// Refs it returns must each name a module, kind and ID.
	ParseSubjects SubjectsFunc
}

// The v2 defaults (the v2 registry's types.go:234,239). Names coined by F2-01.
const (
	DefaultDebounceWindow  = 5 * time.Second
	DefaultDebounceMaxWait = 60 * time.Second

	// DefaultDebounceMaxSubjects is Debounce.MaxSubjects when unset (F5-18,
	// ruling D4): the scale of one dispatch pass.
	DefaultDebounceMaxSubjects = 1000
)

// Notify says where a run appears. The zero value means "by trigger":
// NotifyAlert for a manual run, NotifyActivity for a scheduled one.
type Notify uint8

const (
	NotifyAlert    Notify = iota + 1 // the bell badge and the activity timeline
	NotifyActivity                   // the activity timeline only
)

// For is where a run started by t appears: n itself when the definition set
// one, otherwise the zero value's rule, NotifyAlert for a manual start and
// NotifyActivity for every start the system made (a schedule, the window, a
// parent, a resume, the outbox, a debounce flush).
func (n Notify) For(t Trigger) Notify {
	if n != 0 {
		return n
	}
	if t == TriggerManual {
		return NotifyAlert
	}
	return NotifyActivity
}

// String is the wire word: "alert", "activity", or "" for the zero value.
func (n Notify) String() string {
	switch n {
	case NotifyAlert:
		return "alert"
	case NotifyActivity:
		return "activity"
	}
	return ""
}

// ReadySignal is a readiness component a definition waits for before
// dispatch (05-health §5H.3.1).
type ReadySignal = health.ComponentID

// SignalStorage is core storage's readiness; the default Ready set.
const SignalStorage ReadySignal = "core.storage"

// LaneID is "<module>.<name>", e.g. "books.audio-decode".
type LaneID string

// Lane is a module-declared capacity class items may be handed to (A5).
type Lane struct {
	ID              LaneID
	Title           string
	Capacity        func() int // current capacity (e.g. connected remote workers); re-read on lease
	NoLocalFallback bool       // work declared for this lane must not run in-process if no capacity
}

// LaneLease is one leased unit of a lane's capacity.
type LaneLease interface {
	Release()
	Context() context.Context // canceled if the lane revokes the lease
}

// KindDial is one entry of the operator dial core.tasks.kinds (5T.10):
// ParallelismCap lowers any declared worker count of the kind at run time.
type KindDial struct {
	ParallelismCap int `json:"parallelism_cap"`
}

// TaskSpec is one function that runs once.
type TaskSpec[P, R any] struct {
	Common
	Run func(rc *RC, p P) (R, error)
}

// BatchSpec is a source plus a per-item function; the runner owns the loop.
type BatchSpec[P, T, R any] struct {
	Common
	Source        func(rc *RC, p P) (Source[T], error)
	Item          func(ic *ItemRC, p P, item T) error // MUST be idempotent
	Finish        func(rc *RC, p P, s Summary) (R, error)
	Parallelism   Parallelism          // required (N8); FromParam allowed here
	PartitionBy   func(T) string       // one key per item: same key -> same worker, in order
	ExclusiveRefs func(T) []entity.Ref // many refs per item: overlapping items never run at once (5T.3.4)
	ChunkSize     int                  // 0 = 256
	ItemTimeout   time.Duration        // clock starts after the pause gate and ref locks
	OnItemError   BatchErrorPolicy     // zero = BatchContinue (count failed, continue; v3 Continue); BatchStop stops dispatch
	Label         func(T) string       // pure function of the item; runs in workers
}

// BatchErrorPolicy is what an item error does to a Batch run. Its zero value
// is BatchContinue, the v3 default, so a Batch that says nothing keeps going;
// BatchStop must be stated. It is a type of its own because ErrorMode's zero
// value is FailFast, and a Batch could not otherwise tell "unset" from an
// explicit FailFast.
type BatchErrorPolicy uint8

const (
	BatchContinue BatchErrorPolicy = iota // count the item failed and go on (ErrorMode Collect)
	BatchStop                             // stop dispatching on the first error (ErrorMode FailFast)
)

// String names the policy ("continue", "stop"), or "unknown".
func (p BatchErrorPolicy) String() string {
	switch p {
	case BatchContinue:
		return "continue"
	case BatchStop:
		return "stop"
	default:
		return "unknown"
	}
}

// itemsMode maps the policy onto the item loop's ErrorMode. The Batch runner
// F2-03 adds to this package drives its items through the RunItems loop and
// passes this as ItemsOptions.OnError.
func (p BatchErrorPolicy) itemsMode() ErrorMode {
	if p == BatchStop {
		return FailFast
	}
	return Collect
}

// DefaultChunkSize is BatchSpec.ChunkSize when it is zero. Name coined by F2-01.
const DefaultChunkSize = 256

// FixerSpec plans rows, lets a person approve some, then applies exactly
// those, re-evaluating each against the plan.
type FixerSpec[P, C any] struct {
	Common      // Effects must be Writes(...); Approval with PlanRequired required
	Candidates  func(rc *RC, p P) (Source[C], error)
	Load        func(rc *RC, p P, rowID string) (C, bool, error)
	Evaluate    func(ic *ItemRC, p P, c C) (Row, error) // read-only; runs at plan AND apply
	Apply       func(ic *ItemRC, w Writer, p P, row Row) error
	Parallelism Parallelism
	PartitionBy func(Row) string // optional; Row.Subjects always act as ExclusiveRefs at apply
	// BeginApply optionally takes a restore point after approval and before
	// workers start. Its cleanup can pin the point and return an offer.
	BeginApply func(rc *RC) (restorePoint string, end func(applied, skipped, failed int, stopped bool) any)
	AfterApply func(rc *RC, applied []string) error
	Guards     []Guard
}

// spec is the one Definition implementation.
type spec struct {
	kind     Kind
	shape    Shape
	common   Common
	par      Parallelism
	problems []error
	run      runners // the type-erased body (erased.go)
}

func (s *spec) Kind() Kind   { return s.kind }
func (s *spec) Shape() Shape { return s.shape }
func (s *spec) spec() *spec  { return s }

func (s *spec) problem(format string, args ...any) {
	s.problems = append(s.problems, fmt.Errorf("tasks: %s: %s", s.kind, fmt.Sprintf(format, args...)))
}

// Task builds a Task definition. It never panics; see Problems.
func Task[P, R any](kind Kind, s TaskSpec[P, R]) Definition {
	d := newSpec(kind, ShapeTask, s.Common)
	if s.Run == nil {
		d.problem("Task has no Run")
	}
	d.run = eraseTask(kind, s)
	return d
}

// Batch builds a Batch definition. It never panics; see Problems.
func Batch[P, T, R any](kind Kind, s BatchSpec[P, T, R]) Definition {
	d := newSpec(kind, ShapeBatch, s.Common)
	d.par = s.Parallelism
	d.parallelismProblems()
	if s.Source == nil {
		d.problem("Batch has no Source")
	}
	if s.Item == nil {
		d.problem("Batch has no Item")
	}
	if s.PartitionBy != nil && s.ExclusiveRefs != nil {
		d.problem("Batch sets both PartitionBy and ExclusiveRefs")
	}
	if s.ChunkSize < 0 {
		d.problem("ChunkSize %d is negative", s.ChunkSize)
	}
	if s.ItemTimeout < 0 {
		d.problem("ItemTimeout %s is negative", s.ItemTimeout)
	}
	if s.OnItemError > BatchStop {
		d.problem("unknown OnItemError %d", s.OnItemError)
	}
	d.run = eraseBatch(kind, s)
	return d
}

// Fixer builds a Fixer definition. It never panics; see Problems.
func Fixer[P, C any](kind Kind, s FixerSpec[P, C]) Definition {
	d := newSpec(kind, ShapeFixer, s.Common)
	d.par = s.Parallelism
	d.parallelismProblems()
	if s.Effects.Declared() && s.Effects.IsReadOnly() {
		d.problem("a Fixer's Effects must be Writes(...)")
	}
	switch {
	case s.Approval == nil:
		d.problem("a Fixer needs Approval")
	case !s.Approval.PlanRequired:
		d.problem("a Fixer's Approval needs PlanRequired: every apply run applies an approved plan")
	}
	for _, f := range []struct {
		name    string
		missing bool
	}{
		{"Candidates", s.Candidates == nil}, {"Load", s.Load == nil},
		{"Evaluate", s.Evaluate == nil}, {"Apply", s.Apply == nil},
	} {
		if f.missing {
			d.problem("Fixer has no %s", f.name)
		}
	}
	d.run = eraseFixer(kind, s)
	return d
}

// validArmName reports whether name is a RouteStarts arm name: non-empty
// lower-case letters, digits, '.', '-' and '_' (it is recorded as route:<name>).
func validArmName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// routeStartProblems records what is wrong with the kind's RouteStarts arms
// (F5-18), in name order: a name route:<name> cannot record, or a Req that
// names no scopes.
func (s *spec) routeStartProblems(arms map[string]RouteStart) {
	for _, name := range slices.Sorted(maps.Keys(arms)) {
		if !validArmName(name) {
			s.problem("RouteStarts: arm name %q is not lower-case letters, digits, '.', '-' or '_'", name)
		}
		switch req := arms[name].Req; req.Kind() {
		case rbac.KindAllOf, rbac.KindAnyOf:
		default:
			s.problem("RouteStarts[%s].Req must name scopes (rbac.AllOf, rbac.AnyOf or rbac.Need), not %s", name, req)
		}
	}
}

// routeStartShapeProblems records an arm on a kind with an Approval (a
// route-started plan must never reach approve) or on a window kind.
func (s *spec) routeStartShapeProblems() {
	if len(s.common.Perms.RouteStarts) == 0 {
		return
	}
	if s.common.Approval != nil {
		s.problem("RouteStarts and Approval are exclusive: a route-started plan must never reach approve")
	}
	if _, ok := WindowName(s.kind); ok {
		s.problem("RouteStarts on a window kind: a window starts natively, never through a route arm")
	}
}

// WithRouteStarts returns d with arms added to its Perms.RouteStarts, for an
// app that declares its route arms beside the routes rather than where each
// kind is built (F5-18 RouteStarts). d is not changed. An arm d already
// declares, or one that is malformed, is recorded as a problem on the result
// (Problems), so registration refuses it like any constructor problem.
func WithRouteStarts(d Definition, arms map[string]RouteStart) Definition {
	if d == nil {
		return nil
	}
	src := d.spec()
	out := &spec{kind: src.kind, shape: src.shape, common: src.common.clone(), par: src.par,
		problems: slices.Clone(src.problems), run: src.run}
	had := len(out.common.Perms.RouteStarts) > 0
	if out.common.Perms.RouteStarts == nil {
		out.common.Perms.RouteStarts = make(map[string]RouteStart, len(arms))
	}
	for _, name := range slices.Sorted(maps.Keys(arms)) {
		if _, dup := out.common.Perms.RouteStarts[name]; dup {
			out.problem("RouteStarts: arm %q is declared twice", name)
			continue
		}
		out.common.Perms.RouteStarts[name] = arms[name]
	}
	out.routeStartProblems(arms)
	if !had {
		out.routeStartShapeProblems()
	}
	return out
}

// WithNotify returns d with its Notify set to n, for an app that decides where
// its runs appear for all of its kinds at once rather than where each kind is
// built (F5-18: books keeps HEAD's bell, which rang for system-started runs
// too). d is not changed. A d that already declares a different Notify, or an
// n that is not a level, is recorded as a problem on the result (Problems), so
// registration refuses it like any constructor problem.
func WithNotify(d Definition, n Notify) Definition {
	if d == nil {
		return nil
	}
	src := d.spec()
	out := &spec{kind: src.kind, shape: src.shape, common: src.common.clone(), par: src.par,
		problems: slices.Clone(src.problems), run: src.run}
	switch {
	case n == 0 || n > NotifyActivity:
		out.problem("WithNotify: unknown Notify %d", n)
	case out.common.Notify != 0 && out.common.Notify != n:
		out.problem("WithNotify: the kind already declares Notify %s, not %s", out.common.Notify, n)
	default:
		out.common.Notify = n
	}
	return out
}

// manageProblem is what is wrong with a Permissions.Manage, or "" for a scoped
// requirement. Only AllOf and AnyOf (rbac.Need included) name scopes; the zero
// value, Public, AnyAuthenticated, Delegated and the legacy atoms would either
// be refused by every checker or, for the first two, satisfied by anyone, which
// would turn the AND with Cancel or Approve into that operation's only gate.
func manageProblem(r rbac.Requirement) string {
	switch r.Kind() {
	case rbac.KindAllOf, rbac.KindAnyOf:
		return ""
	case rbac.KindInvalid:
		return "Perms.Manage is required (the scopes that may cancel, discard, decide or approve this kind's runs, ANDed with the operation's own)"
	default:
		return "Perms.Manage must name scopes (rbac.AllOf, rbac.AnyOf or rbac.Need), not " + r.String()
	}
}

func (s *spec) parallelismProblems() {
	if err := s.par.Validate(); err != nil {
		s.problems = append(s.problems, fmt.Errorf("tasks: %s: Parallelism %s: %w", s.kind, s.par, err))
	}
}

// newSpec records every Common problem a constructor can see. The checks
// that need the registering module or the config schema (kind prefix, scope
// namespaces, declared resources, schedule key ownership, Every outside the
// relay, PrioritySystem on a module kind) are the kernel's at registration.
func newSpec(kind Kind, shape Shape, c Common) *spec {
	c = c.clone() // the definition owns its Common: a caller's later edit changes nothing
	d := &spec{kind: kind, shape: shape, common: c}
	if _, err := ParseKind(string(kind)); err != nil {
		d.problems = append(d.problems, err)
	}
	if c.Title == "" {
		d.problem("Title is required")
	}
	for _, p := range c.Effects.problems() {
		d.problem("%s", p)
	}
	if c.Perms.Start.IsZero() {
		d.problem("Perms.Start is required")
	}
	if p := manageProblem(c.Perms.Manage); p != "" {
		d.problem("%s", p)
	}
	if !c.Resume.valid() {
		d.problem("Resume is required (ResumeContinue, ResumeFromZero, ResumeDrop or ResumeAsk), got %d", c.Resume)
	}
	if c.Yields && c.Resume != ResumeContinue {
		d.problem("Yields requires ResumeContinue")
	}
	for _, p := range c.Cancel.problems() {
		d.problem("%s", p)
	}
	if c.ConcurrencyKey != "" && !c.ConcurrencyKey.valid() {
		d.problem("ConcurrencyKey %q is not <module>.<name>", c.ConcurrencyKey)
	}
	switch {
	case c.PreviewKey != "" && !c.Effects.IsPreviewReads():
		d.problem("PreviewKey %q is set but Effects does not declare PreviewReads", c.PreviewKey)
	case c.PreviewKey != "" && !c.PreviewKey.valid():
		d.problem("PreviewKey %q is not <module>.<name>", c.PreviewKey)
	case c.Effects.IsPreviewReads() && c.PreviewKey == "" && c.ConcurrencyKey != "" && c.ConcurrencyKey != Key(d.kind):
		// A ConcurrencyKey other than the kind's own may be shared with other
		// kinds and guard more than library writes (a shared in-memory state,
		// a provider's rate), so what a dry run gives up of it is the kind's to
		// say: PreviewKey equal to ConcurrencyKey keeps the exclusion, any
		// other key leaves it.
		d.problem("Effects.PreviewReads with ConcurrencyKey %q needs a PreviewKey (the same key keeps the exclusion)", c.ConcurrencyKey)
	}
	for _, k := range c.NotWhile {
		if _, err := ParseKind(string(k)); err != nil {
			d.problem("NotWhile: %v", err)
		}
	}
	for i, k := range c.Enqueues {
		if _, err := ParseKind(string(k)); err != nil {
			d.problem("Enqueues: %v", err)
		} else if slices.Contains(c.Enqueues[:i], k) {
			d.problem("Enqueues: %s is listed twice", k)
		}
	}
	// A fold that ignores the params (AnyParams) or unions them (Merge) hands one
	// starter's run to another, and a run that enqueues children (Enqueues) or is a
	// window carries what its starter was checked for (RunRecord.ChildrenChecked,
	// WindowChecked). stageFold keeps such a run to its own actor and set, but a
	// kind that folds by policy across actors is the shape that rule exists for:
	// it must say so by opting into SameActorOnly.
	if (c.Dedupe.AnyParams || c.Dedupe.Merge != nil) && !c.Dedupe.SameActorOnly {
		if len(c.Enqueues) > 0 {
			d.problem("Dedupe.AnyParams or Dedupe.Merge with Enqueues needs Dedupe.SameActorOnly: a start folded into another actor's run would drive children admitted on that actor's grants")
		}
		if _, ok := WindowName(kind); ok {
			d.problem("Dedupe.AnyParams or Dedupe.Merge on a window kind needs Dedupe.SameActorOnly: a start folded into another actor's window would run the members that actor was checked for")
		}
	}
	if c.Priority > PrioritySystem {
		d.problem("unknown Priority %d", c.Priority)
	}
	if c.Timeout < 0 || c.Timeout > MaxTimeout {
		d.problem("Timeout %s is outside [0, %s]", c.Timeout, MaxTimeout)
	}
	if c.ProgressTimeout < 0 {
		d.problem("ProgressTimeout %s is negative", c.ProgressTimeout)
	}
	if c.Schedule != nil {
		for _, p := range c.Schedule.problemsFor(c.Effects.Declared() && !c.Effects.IsReadOnly()) {
			d.problem("%s", p)
		}
	}
	d.routeStartProblems(c.Perms.RouteStarts)
	d.routeStartShapeProblems()
	if c.Approval != nil {
		if c.Perms.Approve.IsZero() {
			d.problem("Approval needs Perms.Approve")
		}
		if c.Approval.MaxPlanAge < 0 {
			d.problem("Approval.MaxPlanAge %s is negative", c.Approval.MaxPlanAge)
		}
	}
	for _, r := range c.Ready {
		if r == "" {
			d.problem("Ready names an empty component")
		}
	}
	for _, l := range c.Lanes {
		if _, err := ParseKind(string(l)); err != nil {
			d.problem("Lanes: %q is not <module>.<name>", l)
		}
	}
	if db := c.Debounce; db != nil {
		if db.Window < 0 || db.MaxWait < 0 {
			d.problem("Debounce durations must not be negative")
		}
		if db.MaxWait > 0 && db.MaxWait < max(db.Window, 0) {
			d.problem("Debounce.MaxWait %s is below Window %s", db.MaxWait, db.Window)
		}
		if db.Recheck < 0 {
			d.problem("Debounce.Recheck must not be negative")
		}
		if db.MaxSubjects < 0 {
			d.problem("Debounce.MaxSubjects must not be negative")
		}
		// A Debounce start is held, not made: it returns no run (RunRef.Debounced,
		// no ID), and the run the flush starts later belongs to no caller. Every
		// rule below names something that needs the run now or one caller's run:
		// a queued run to fold into, a timer that starts a run, a plan a person
		// approves, a window that awaits its members.
		if c.Dedupe.AnyParams || c.Dedupe.Key != nil || c.Dedupe.Merge != nil {
			d.problem("Debounce with a Dedupe policy (AnyParams, Key or Merge): a held start folds into no queued run, so the policy would never apply")
		}
		if c.Schedule != nil {
			d.problem("Debounce with a Schedule: a timer's start is held, not made, so the schedule would never record a run")
		}
		if c.Approval != nil { // a Fixer always has one (it is refused without)
			d.problem("Debounce with Approval (every Fixer has one): a held start has no run for a person to approve")
		}
		if _, ok := WindowName(kind); ok {
			d.problem("Debounce on a window kind: the window awaits its own run")
		}
		if c.Perms.SystemStart == "" {
			d.problem("Debounce without Perms.SystemStart: the run a flush starts is the executor's own start of the kind, and that start takes the system actor of the kind's module past Start only for a kind that carries a reviewed SystemStart reason")
		}
		if r := db.Requires; r != nil {
			if r.Name == "" {
				d.problem("Debounce.Requires needs a Name")
			}
			if r.Check == nil {
				d.problem("Debounce.Requires %q needs a Check", r.Name)
			}
		}
	}
	if c.Notify > NotifyActivity {
		d.problem("unknown Notify %d", c.Notify)
	}
	return d
}

// Problems returns every problem the definition's constructor recorded, in a
// stable order; nil when it has none. Registration fails on any (5T.3.1). A
// Parallelism problem wraps ErrNoParallelism. Name coined by F2-01.
func Problems(d Definition) []error {
	if d == nil {
		return []error{errors.New("tasks: nil Definition")}
	}
	return slices.Clone(d.spec().problems)
}

// PreviewKeyOf is the key a Preview run of a PreviewReads definition holds in
// place of its ConcurrencyKey: c.PreviewKey, else Key(kind)+".preview". Two
// Preview runs of the kind still exclude each other on it; they no longer
// exclude, or wait for, a Live run on the ConcurrencyKey, and a stand-down of
// the ConcurrencyKey neither defers nor quiesces them. "" when c does not
// declare PreviewReads (the run holds its ConcurrencyKey in every mode).
func PreviewKeyOf(kind Kind, c Common) Key {
	switch {
	case !c.Effects.IsPreviewReads():
		return ""
	case c.PreviewKey != "":
		return c.PreviewKey
	default:
		return Key(string(kind) + ".preview")
	}
}

// CommonOf returns a copy of the Common a definition was built with, as
// given (no defaults applied): editing it, or what its pointers and slices
// reach, never changes the definition. For the kernel and the executor. Name
// coined by F2-01.
func CommonOf(d Definition) Common {
	if d == nil {
		return Common{}
	}
	return d.spec().common.clone()
}

// clone deep-copies the pointers and slices of c, so a definition and the
// caller that built it never share Schedule, Approval, Debounce, NotWhile, Enqueues,
// Ready or Lanes.
func (c Common) clone() Common {
	c.Perms.RouteStarts = maps.Clone(c.Perms.RouteStarts)
	c.NotWhile = slices.Clone(c.NotWhile)
	c.Enqueues = slices.Clone(c.Enqueues)
	c.Ready = slices.Clone(c.Ready)
	c.Lanes = slices.Clone(c.Lanes)
	c.Schedule = c.Schedule.clone()
	if c.Approval != nil {
		a := *c.Approval
		c.Approval = &a
	}
	if c.Debounce != nil {
		db := *c.Debounce
		if db.Requires != nil {
			r := *db.Requires
			db.Requires = &r
		}
		c.Debounce = &db
	}
	return c
}

// ParallelismOf returns a Batch's or Fixer's declared Parallelism; a Task has
// none (the zero value). Name coined by F2-01.
func ParallelismOf(d Definition) Parallelism {
	if d == nil {
		return Parallelism{}
	}
	return d.spec().par
}
