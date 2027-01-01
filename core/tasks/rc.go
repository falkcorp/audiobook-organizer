// file: core/tasks/rc.go
// guid: 485cb90e-f19f-43ac-911a-0ba9d24400dc

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/lifecycle"
)

// RunID is opaque; assigned by RunStore.NewID (5T.3.13); an imported run keeps
// HEAD's op ID (5T.8.3), so app rows that name it still resolve.
type RunID string

// Mode is a run's mode.
type Mode uint8

const (
	ModePreview Mode = iota + 1
	ModeLive
)

// String names the mode ("preview", "live"), or "unset".
func (m Mode) String() string {
	switch m {
	case ModePreview:
		return "preview"
	case ModeLive:
		return "live"
	default:
		return "unset"
	}
}

// ModeRequest is the mode a start asks for: unset, preview or live. Only the
// HTTP route and Client.Start resolve ModeRequestUnset (Preview for writers, Live for
// ReadOnly defs, 5T.3.7); every other starter must state it (ErrModeUnset).
// The constant names are coined by F2-01.
type ModeRequest uint8

const (
	ModeRequestUnset ModeRequest = iota
	ModeRequestPreview
	ModeRequestLive
)

// Mode is the requested mode, false for ModeRequestUnset or an unknown value.
// Accessor coined by F2-01.
func (r ModeRequest) Mode() (Mode, bool) {
	switch r {
	case ModeRequestPreview:
		return ModePreview, true
	case ModeRequestLive:
		return ModeLive, true
	default:
		return 0, false
	}
}

// Trigger is what started a run.
type Trigger string

// The triggers (5T.3.3). Constant names coined by F2-01.
const (
	TriggerManual   Trigger = "manual"
	TriggerSchedule Trigger = "schedule"
	TriggerWindow   Trigger = "window"
	TriggerOnStart  Trigger = "on_start"
	TriggerOutbox   Trigger = "outbox"
	TriggerParent   Trigger = "parent"
	TriggerResume   Trigger = "resume"
	// TriggerDebounce is a run the executor's debounce flush started: it
	// collected the starts of a Debounce kind for a window and enqueued one run
	// for their subjects (F5-18).
	TriggerDebounce Trigger = "debounce"
)

// Actor is who started or acted on a run. A person has UserID and the
// AuthMethod it signed in with; a system actor (schedules, the relay, a
// module's own starts) has System set to the owning module's ID, or "core".
// The System field is coined by F2-01.
type Actor struct {
	UserID     string
	AuthMethod string // session | token | system; never derived from an unsigned header
	System     string
}

// RunRef names a run a start created or folded into.
type RunRef struct {
	ID       RunID
	Existing bool // the start folded into (dedupe) or replayed (idempotency) an existing run; coined by F2-01
	// Debounced: the start of a Debounce kind was held for its window, not made
	// into a run. ID is empty: the run the flush will enqueue for the subject
	// does not exist yet and is not this caller's (it may carry other callers'
	// subjects too), so there is nothing to Get, Await or cancel.
	Debounced bool
}

// Outcome is how an awaited child run ended (rc.Await). Result is set on a
// failed, timed-out or canceled run too when the run returned a non-zero result
// beside its error (F5-18d), so a caller decides success by State, never by
// whether Result is set.
type Outcome struct {
	State  RunState
	Result json.RawMessage
	Err    string
}

// StartOption adjusts a child start made with rc.Enqueue. Coined by F2-01.
type StartOption func(*StartRequest)

// Hold is a held stand-down (rc.StandDown). Release it when the write phase
// ends; the executor also releases it when the run ends.
//
// The hold is a lease (core.tasks.standdown_lease, 5m as HEAD's). Every
// Writer.Do, every item start and every progress report (Progress.Set and
// Progress.Tick) of the holding run renews it, as HEAD renewed on every
// UpdateProgress; a run that works between those calls Renew from its own
// progress points. The lease tracks progress, not liveness: a run that stops
// reaching a renew point loses the hold. The executor then cancels the run's
// context with cause ErrHoldLost, the run's writer refuses its next write
// (ErrFenced wrapping ErrHoldLost) and the key dispatches again.
type Hold interface {
	// Release gives the hold back. Safe to call more than once, from any
	// goroutine, and after the lease lapsed.
	Release()
	// Renew extends this hold's lease by a full lease from now and returns nil
	// while the run still holds it. It returns an error that wraps ErrHoldLost
	// once the lease had already lapsed (the hold is then gone for good: no later
	// Renew succeeds and the run's writer refuses with ErrFenced) and once the
	// hold was released; a released hold is never revived, and a Renew after
	// Release never touches the lease of another holder of the same key. Safe for
	// concurrent use by the run's pool workers.
	Renew() error
}

// The causes an RC context is canceled with (context.Cause). All wrap
// context.Canceled or context.DeadlineExceeded so existing errors.Is checks hold.
var (
	ErrCanceled = fmt.Errorf("tasks: run canceled: %w", context.Canceled) // operator cancel
	//archtest:allow-var spec-mandated re-export of lifecycle.ErrShutdown (05-tasks 5T.3.3, 03 3.3 L0): an error value, not a map, slice, func, pointer or chan
	ErrShutdown     = lifecycle.ErrShutdown                                                              // process shutdown; re-exported from core/lifecycle
	ErrQuiesced     = fmt.Errorf("tasks: run quiesced: %w", context.Canceled)                            // stand-down or pause-for-requeue
	ErrTimedOut     = fmt.Errorf("tasks: run timed out: %w", context.DeadlineExceeded)                   // attempt Timeout
	ErrAbandoned    = fmt.Errorf("tasks: run abandoned after its cancel grace: %w", context.Canceled)    // grace expired after a cancel; fence revoked
	ErrItemsStopped = fmt.Errorf("tasks: a sibling item failed; dispatch stopped: %w", context.Canceled) // FailFast sibling stop (item ctx only)
)

// ErrContinueInPlace: return it (after Checkpoint) to be re-queued under the
// SAME RunID with a fresh Timeout. Honoured only for Resume == ResumeContinue,
// only if this attempt reported progress past its starting point AND
// checkpointed since it started; otherwise the run fails with a message saying
// which proof was missing (current rule, continue_in_place.go:31-41).
var ErrContinueInPlace = errors.New("tasks: yielded before deadline; continue in place")

// RunHost is the executor's handle behind one RC (F2-03 implements it in
// core/internal/executor; taskstest.FakeRun implements it for tests). It is
// not an app-facing interface: an app never implements it. A test double
// implements it by embedding taskstest.FakeRun and overriding the methods it
// needs, because RunHost may grow methods in any release. Every RC method
// delegates to it, and RunItems/RunSeq/ForEach reach the run's CPU budget,
// pause gate, ref-lock table, liveness and stand-down hold only through it.
// The executor's run behaviour lives behind it; F2-03 still adds, in this
// package, the unexported runner closures the Task, Batch and Fixer
// constructors store (seams.d/F2-01.md). Name coined by F2-01.
type RunHost interface { //nolint:interfacebloat // one run handle: every RC method delegates to it (05-tasks 5T.3.3), plus the loop hooks of 5T.3.2's table
	Context() context.Context
	RunID() RunID
	Kind() Kind
	Mode() Mode
	Trigger() Trigger
	Actor() Actor
	Log() *slog.Logger
	Writer() Writer
	Resumed() bool
	Deadline() time.Time
	ShouldYield() bool
	Phase(name string) (end func())
	// Checkpoint and Restore persist a named JSON value of the run
	// (RunStore.SaveCheckpoint); RC.Checkpoint uses the name "".
	Checkpoint(name string, v any) error
	Restore(name string, v any) (bool, error)
	// ReportProgress is a Task's Progress.Set; Note its status line; Touch
	// stamps liveness without a number.
	ReportProgress(done int64, total Total)
	// ReportUpdate is Progress.Update: ReportProgress and Note in one call, so
	// the position and the status line are published together.
	ReportUpdate(done int64, total Total, msg string)
	Note(msg string)
	Touch()
	Enqueue(kind Kind, params any, opts ...StartOption) (RunRef, error)
	Await(ref RunRef) (Outcome, error)
	StandDown(key Key) (Hold, error)
	LockRefs(ctx context.Context, refs ...entity.Ref) (release func(), err error)
	Lane(ctx context.Context, id LaneID) (LaneLease, error)

	// CapWorkers lowers a declared worker count by the operator dial
	// core.tasks.kinds[<kind>].parallelism_cap; it never raises it.
	CapWorkers(declared int) int
	// AwaitUnpaused parks a worker on the executor's pause gate.
	AwaitUnpaused(ctx context.Context) error
	// TakeTurn admits one item (AwaitTurn).
	TakeTurn(ctx context.Context) (release func(), err error)
	// AcquireCPU takes one core.tasks.cpu_slots slot (CPU() workers only).
	AcquireCPU(ctx context.Context) (release func(), err error)
	// RenewHold renews the run's stand-down hold, if it holds one; an error
	// means the hold is lost and fails the item before its write.
	RenewHold(ctx context.Context) error
	// ItemsProgress delivers a loop's absolute completion count (in
	// completion order, under one lock) and the current item's label; each
	// call also touches liveness.
	ItemsProgress(done, total int64, current string)
}

// hostKey is the context key under which an RC context carries its host, so
// ForEach and LockRefs can tell a ctx that descends from a run.
type hostKey struct{}

func hostFrom(ctx context.Context) RunHost {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(hostKey{}).(RunHost)
	return h
}

// RunIDFrom is the ID of the run ctx descends from (RC.Context), or "" outside a
// run. It is for code a run reaches through a seam that carries only the ctx,
// such as a hook that stamps the rows it writes; a body has rc.RunID.
func RunIDFrom(ctx context.Context) RunID {
	if h := hostFrom(ctx); h != nil {
		return h.RunID()
	}
	return ""
}

// AwaitUnpaused parks the caller while the run ctx descends from is held: by the
// operator pause, or by a Guaranteed run (Common.Guaranteed). It returns nil at
// once when nothing holds the run or ctx belongs to no run, and ctx's cause when
// ctx ends first. Time spent parked does not count against the run's Timeout or
// ProgressTimeout, and the run's stand-down holds are kept alive.
//
// A body with a loop of its own calls it between items (AwaitTurn when it has
// several workers), holding no lock and no open write.
func AwaitUnpaused(ctx context.Context) error {
	if h := hostFrom(ctx); h != nil {
		return h.AwaitUnpaused(ctx)
	}
	return nil
}

// turnKey marks a context below an item that holds a turn.
type turnKey struct{}

// AwaitTurn is AwaitUnpaused for one item of a loop with several workers. When
// the run is PriorityLow and a run of a higher priority is live, it also waits
// until no other item of the run is in flight, so the run goes on, one item at a
// time. The item works under the returned context and calls release when it ends;
// a loop nested in the item shares its turn. Outside a run it returns at once.
//
// ForEach calls it before every item. The caller holds no lock and no open write.
func AwaitTurn(ctx context.Context) (item context.Context, release func(), err error) {
	h := hostFrom(ctx)
	if h == nil {
		return ctx, func() {}, nil
	}
	if err := h.AwaitUnpaused(ctx); err != nil {
		return ctx, nil, err
	}
	if ctx.Value(turnKey{}) != nil {
		return ctx, func() {}, nil
	}
	if release, err = h.TakeTurn(ctx); err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, turnKey{}, true), release, nil
}

// RC is one run's context: what a definition's body receives.
type RC struct {
	closingSummary string
	successSummary string
	h              RunHost
	ctx            context.Context
	// summarized is set once the run's own code called Progress.Summary, so
	// the runner's automatic summary (summarize) does not overwrite it.
	summarized *atomic.Bool
}

// NewRC wraps the executor's run handle h. It is for core/internal/executor
// and taskstest; an app never builds an RC. A nil h returns nil, which the
// loops refuse with ErrNoRunContext. Name coined by F2-01.
func NewRC(h RunHost) *RC {
	if h == nil {
		return nil
	}
	return &RC{h: h, ctx: context.WithValue(h.Context(), hostKey{}, h), summarized: new(atomic.Bool)}
}

// Context is canceled on cancel, timeout, quiesce, shutdown (cause tells which).
func (rc *RC) Context() context.Context { return rc.ctx }

// RunID is the run's ID.
func (rc *RC) RunID() RunID { return rc.h.RunID() }

// Kind is the run's kind.
func (rc *RC) Kind() Kind { return rc.h.Kind() }

// Mode is the run's mode.
func (rc *RC) Mode() Mode { return rc.h.Mode() }

// Trigger is Manual, Schedule, Window, OnStart, Outbox, Parent or Resume.
func (rc *RC) Trigger() Trigger { return rc.h.Trigger() }

// Actor is who started the run; the system actor for schedules.
func (rc *RC) Actor() Actor { return rc.h.Actor() }

// Log has run_id and kind attached (05-logging child logger).
func (rc *RC) Log() *slog.Logger { return rc.h.Log() }

// Progress is the run's progress handle.
func (rc *RC) Progress() *Progress { return &Progress{h: rc.h, summarized: rc.summarized} }

// Phase names the current phase until end is called.
func (rc *RC) Phase(name string) (end func()) { return rc.h.Phase(name) }

// Writer is nil for ReadOnly defs; intent-recording in Preview.
func (rc *RC) Writer() Writer { return rc.h.Writer() }

// ResultLimiter is the optional capability of a RunHost that knows how large a
// Result the run's terminal commit can store. It is a separate interface so
// RunHost keeps its method set (adding a method to an interface is an
// incompatible change for every implementor); the executor's run handle
// implements it.
type ResultLimiter interface {
	// ResultLimit is the most bytes of Result and Error together the run's end
	// can carry: the store's batch limit less the rest of the run's record and
	// an allowance for the events and index entries committed with it, floored
	// at 0. ok is false when the host cannot tell.
	ResultLimit() (n int, ok bool)
}

// ResultLimit is the size, in bytes, a Result (with the run's Error) may reach
// before the store refuses the run's end; ok is false when the host does not
// know (a host without storage, or one that predates the capability), in which
// case a caller keeps its own fixed bound. A Result over the limit is not lost:
// the executor stores the run failed with a bounded record (05-tasks 5T.11),
// but its Result is gone, so a job that can produce a large one checks this
// first.
func (rc *RC) ResultLimit() (int, bool) {
	if l, ok := rc.h.(ResultLimiter); ok {
		return l.ResultLimit()
	}
	return 0, false
}

// Checkpoint JSON-encodes v into the run's checkpoint record.
func (rc *RC) Checkpoint(v any) error { return rc.h.Checkpoint("", v) }

// Restore decodes the run's checkpoint into v; false when there is none.
func (rc *RC) Restore(v any) (bool, error) { return rc.h.Restore("", v) }

// PutRow inserts or replaces one result by ID in this run's ledger. The
// attempt must still own the run and the store must implement RowPutter.
func (rc *RC) PutRow(row Row) error {
	h, ok := rc.h.(interface{ PutRow(Row) error })
	if !ok {
		return errors.New("tasks: run host does not support PutRow")
	}
	return h.PutRow(row)
}

// ErrReservedCheckpoint reports a name reserved for executor state or the
// unnamed checkpoint.
var ErrReservedCheckpoint = errors.New("tasks: empty and core.* checkpoint names are reserved")

// ValidateCheckpointName checks a named application checkpoint.
func ValidateCheckpointName(name string) error {
	if name == "" || strings.HasPrefix(name, "core.") {
		return fmt.Errorf("%w: %q", ErrReservedCheckpoint, name)
	}
	return nil
}

// CheckpointAs saves v like Checkpoint under a separate name. Use the
// "app." namespace with your application ID, for example "books.state".
// The empty name and the core. prefix are reserved.
func (rc *RC) CheckpointAs(name string, v any) error {
	if err := ValidateCheckpointName(name); err != nil {
		return err
	}
	return rc.h.Checkpoint(name, v)
}

// FlushCheckpoints commits pending checkpoints before a dependent side effect.
// Hosts that persist each checkpoint immediately need no flush hook.
func (rc *RC) FlushCheckpoints() error {
	if h, ok := rc.h.(interface{ FlushCheckpoints() error }); ok {
		return h.FlushCheckpoints()
	}
	return nil
}

// RestoreAs restores a named CheckpointAs value into v, returning false
// when there is no such checkpoint for this attempt.
func (rc *RC) RestoreAs(name string, v any) (bool, error) {
	if err := ValidateCheckpointName(name); err != nil {
		return false, err
	}
	return rc.h.Restore(name, v)
}

// Resumed reports an attempt that resumes an interrupted run.
func (rc *RC) Resumed() bool { return rc.h.Resumed() }

// Deadline is this attempt's Timeout deadline.
func (rc *RC) Deadline() time.Time { return rc.h.Deadline() }

// ShouldYield is true when Deadline - now < YieldMargin (5T.3.6).
func (rc *RC) ShouldYield() bool { return rc.h.ShouldYield() }

// Enqueue starts a child run, parent-linked. The child is the parent's to the
// end: canceling the parent cancels it (its context is canceled with a cause
// wrapping ErrCanceled and its writer refuses), so a body that waits on a child
// (Await) is released by its own context, not by the child's outcome.
func (rc *RC) Enqueue(kind Kind, params any, opts ...StartOption) (RunRef, error) {
	return rc.h.Enqueue(kind, params, opts...)
}

// Await waits for a child run and returns its outcome.
//
// While the child is alive (queued, waiting for its dependencies, running,
// stopping, or quiesced by a stand-down) the executor keeps this run's
// liveness stamped, three times within its ProgressTimeout, so the watchdog
// does not stop a parent for waiting on a long child. After Await returns,
// the run has between two thirds of its ProgressTimeout and all of it before
// it must report again. The stamp is liveness only: it is not progress
// (ErrContinueInPlace still needs a real report) and it leaves the run
// unreported. It is written for as long as any Await of this run is blocked,
// so an Await in a goroutine of the body keeps the run alive even when the
// body's main path is wedged elsewhere.
//
// What ends the wait:
//   - the child reaching a terminal state; the child's own watchdog decides
//     whether a Task child is stalled, and when it stops the child Await
//     returns its outcome;
//   - a cancel, a stop or the Timeout of this run, with that cause. A child
//     no watchdog covers (still queued or waiting, Batch, Fixer,
//     Uninterruptible, or a Task whose own limit exceeds this run's Timeout)
//     is therefore waited on until this run's Timeout;
//   - for a child that can never start while this run runs (its
//     ConcurrencyKey equals this run's, its write set overlaps this run's, or
//     its NotWhile names this run's kind), an immediate error that names the
//     cause (ErrAwaitSelfBlocked in core/internal/executor).
//
// A child that is interrupted (it waits for the next boot) or awaiting a
// decision (it waits for a person) is not alive: nothing stamps this run
// while it waits, so the watchdog stops this run within its ProgressTimeout
// as it would any silent run.
func (rc *RC) Await(ref RunRef) (Outcome, error) { return rc.h.Await(ref) }

// StandDown quiesces running holders of key and keeps new ones queued while
// the hold lives (5T.3.7).
func (rc *RC) StandDown(key Key) (Hold, error) { return rc.h.StandDown(key) }

// LockRefs takes the executor's keyed ref locks, sorted, all-or-wait (5T.3.4).
//
// Inside a RunItems/RunSeq/ForEach item, use ic.LockRefs (or LockRefs with
// the item's context) instead: rc's context carries no item hold, so
// rc.LockRefs on a ref the item holds waits on the item itself, and on any
// other ref it takes locks in stages (see ForEach).
func (rc *RC) LockRefs(refs ...entity.Ref) (release func(), err error) {
	return rc.h.LockRefs(rc.ctx, refs...)
}

// Canceled reports a run context that is done.
func (rc *RC) Canceled() bool { return rc.ctx.Err() != nil }

// Progress is a run's progress handle (rc.Progress()). A Batch or Fixer gets
// its numbers from the runner and RunItems from its loop; a Task sets them.
type Progress struct {
	h RunHost
	// summarized is the RC's flag (nil for a Progress not from an RC).
	summarized *atomic.Bool
}

// Set reports a Task's position.
func (p *Progress) Set(done int64, total Total) { p.h.ReportProgress(done, total) }

// Update reports a Task's position and its status line together. An empty
// msg is Set. Prefer it to Set followed by Note: the executor throttles
// progress writes, and the two calls in a row are two updates, so within one
// throttle window the note reaches the stream only at the window's end while
// Update publishes the position and the line in the same write.
func (p *Progress) Update(done int64, total Total, msg string) {
	p.h.ReportUpdate(done, total, msg)
}

// Tick stamps liveness without a number.
func (p *Progress) Tick() { p.h.Touch() }

// Note sets the free-text status line.
func (p *Progress) Note(msg string) { p.h.Note(msg) }
