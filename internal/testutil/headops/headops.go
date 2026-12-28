// file: internal/testutil/headops/headops.go
// guid: a7c3a24d-9991-4d46-ba3a-3b0dedc0c870

// Package headops is what only HEAD's run shells used of the old operations
// registry: the scan stand-down hold, the result setter and the actor
// permissions option. The shells live on only in tests (the *_head_test.go
// files), which drive the jobs' shared bodies through them, so this is test
// support and not production code. It goes with the registry.
package headops

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// ErrScanRunning prefixes the error an op returns when the scan does not stand
// down for it (HoldScanStandDown).
var ErrScanRunning = errors.New("a library scan is running; try again when it finishes")

// ScanStandDownHold is an op's hold on the scan stand-down. Obtain it with
// HoldScanStandDown, run the op's work under Context() and Reporter(), and end
// with Finish.
type ScanStandDownHold struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	gate     interface{ RenewScanStandDown(string) bool }
	holderID string
	held     bool
	release  func()
	reporter registry.Reporter
	lost     atomic.Bool
	// refs counts the owner (1) plus every Retain not yet done. The gate is
	// released when it reaches zero, so work handed to a background pool keeps
	// the scan down until that work finishes.
	refs      atomic.Int64
	ownerDone sync.Once
}

func newHold(parent context.Context) *ScanStandDownHold {
	hctx, cancel := context.WithCancelCause(parent)
	h := &ScanStandDownHold{ctx: hctx, cancel: cancel, release: func() {}}
	h.refs.Store(1)
	return h
}

// take records a successful acquire and makes the hold reachable from its
// context, so ScanStandDownCheckpoint (and RunItems) can beat it per item from
// code that only has the ctx.
func (h *ScanStandDownHold) take(gate interface{ RenewScanStandDown(string) bool }, holderID string, release func()) {
	h.gate, h.holderID, h.held, h.release = gate, holderID, true, release
	h.ctx = context.WithValue(h.ctx, registry.ScanStandDownHoldKey{}, h)
}

// HoldScanStandDown acquires the scan stand-down for an op that applies metadata.
// It follows acquireScanStandDownForApply (internal/plugins/maintenance) exactly:
// keyed by the op's own id, no gate when there is no controller or no op id (a
// direct-call test or degraded context), and a genuine acquire failure is returned
// as an error the op must fail with, before its first write.
//
// The lease is renewed on the op's own progress heartbeat: every UpdateProgress
// through Reporter() renews it. That is deliberately not a ticker, for the same
// reason backupProgressReporter is not one: a ticker would keep the scanner parked
// for a wedged op. If a renewal fails (the lease lapsed), Context() is canceled
// with taskkit.ErrScanStandDownLost and Finish reports it.
func HoldScanStandDown(ctx context.Context, gate registry.ScanStandDownGate, rep registry.Reporter, reason string) (*ScanStandDownHold, error) {
	h := newHold(ctx)
	h.reporter = rep
	if gate == nil {
		return h, nil
	}
	holderID := taskkit.OpID(rep)
	if holderID == "" {
		return h, nil
	}
	rel, err := gate.AcquireScanStandDown(ctx, holderID, reason)
	if err != nil {
		h.cancel(err)
		return nil, fmt.Errorf("%s: %s and it did not stand down: %w", reason, ErrScanRunning.Error(), err)
	}
	h.take(gate, holderID, rel)
	h.reporter = &standDownReporter{Reporter: rep, hold: h}
	return h, nil
}

// Context is the op's context for its writes; canceled if the lease is lost.
func (h *ScanStandDownHold) Context() context.Context { return h.ctx }

// Reporter is the op's reporter; its UpdateProgress renews the lease.
func (h *ScanStandDownHold) Reporter() registry.Reporter { return h.reporter }

// Held reports whether the gate is actually held (false for the no-gate cases).
func (h *ScanStandDownHold) Held() bool { return h.held }

// Lost reports whether the lease lapsed during the op.
func (h *ScanStandDownHold) Lost() bool { return h.lost.Load() }

// Beat renews the lease. It returns false once the hold is lost, after
// canceling Context with taskkit.ErrScanStandDownLost. Safe for concurrent use by pool
// workers. Renewal is an in-memory map update; the registry throttles the
// marker write it also does, so a per-item beat in a tight loop is cheap.
func (h *ScanStandDownHold) Beat() bool {
	if !h.held {
		return true
	}
	if h.lost.Load() {
		return false
	}
	if !h.gate.RenewScanStandDown(h.holderID) {
		h.lost.Store(true)
		h.cancel(taskkit.ErrScanStandDownLost)
		return false
	}
	return true
}

func (h *ScanStandDownHold) beat() bool { return h.Beat() }

// Checkpoint is the per-item call: it beats the lease and then checks the
// context, returning taskkit.ErrScanStandDownLost for a lost hold and the cancellation
// cause otherwise. Callers stop (skip the item's write) on any non-nil result.
func (h *ScanStandDownHold) Checkpoint() error {
	if !h.Beat() {
		return taskkit.ErrScanStandDownLost
	}
	if h.ctx.Err() != nil {
		return context.Cause(h.ctx)
	}
	return nil
}

// Retain keeps the gate held for work that outlives the caller (a job handed to
// the file-IO pool). Call done when that work finishes, or when it is dropped
// without running; the gate is released once the owner and every Retain are done.
func (h *ScanStandDownHold) Retain() (done func()) {
	h.refs.Add(1)
	var once sync.Once
	return func() { once.Do(h.unref) }
}

func (h *ScanStandDownHold) unref() {
	if h.refs.Add(-1) == 0 {
		h.release()
		h.cancel(nil)
	}
}

// Release ends the owner's share of a request hold (see Retain).
func (h *ScanStandDownHold) Release() { _ = h.Finish(nil) }

// Finish releases the gate (re-queuing the quiesced scan when this was the last
// holder) and returns runErr, joined with taskkit.ErrScanStandDownLost when the lease
// lapsed so the op's failure names the real cause rather than "context canceled".
func (h *ScanStandDownHold) Finish(runErr error) error {
	h.ownerDone.Do(h.unref)
	if h.lost.Load() {
		return errors.Join(taskkit.ErrScanStandDownLost, runErr)
	}
	return runErr
}

// standDownReporter renews the lease on every progress stamp. It forwards the
// optional side interfaces callers type-assert (OpID, InvalidateLibraryStats) so
// wrapping never hides them.
type standDownReporter struct {
	registry.Reporter
	hold *ScanStandDownHold
}

func (s *standDownReporter) UpdateProgress(current, total int, message string) error {
	if !s.hold.beat() {
		_ = s.Reporter.Log(slog.LevelWarn, "scan stand-down lease lost; aborting remaining metadata writes")
	}
	return s.Reporter.UpdateProgress(current, total, message)
}

func (s *standDownReporter) OpID() string { return taskkit.OpID(s.Reporter) }

// TouchLiveness forwards the liveness stamp. Without it an op running under a
// stand-down hold would heartbeat into nothing and be killed as stuck. It does
// not renew the lease: the lease tracks progress, and this is not progress.
func (s *standDownReporter) TouchLiveness() { taskkit.TouchLiveness(s.Reporter) }

func (s *standDownReporter) InvalidateLibraryStats() {
	if inv, ok := s.Reporter.(interface{ InvalidateLibraryStats() }); ok {
		inv.InvalidateLibraryStats()
	}
}

// ReporterSetResult persists v as the operation's result payload.
//
// UNLIKE ReporterOpID, THIS FAILS LOUDLY when the reporter cannot comply. That
// asymmetry is deliberate. ReporterOpID returns "" on absence because an untagged
// activity entry is merely uncorrelated — no worse than before there was an id to
// give it. A dropped result is not benign in the same way: the payload IS the
// operation's output, and the caller that later reads it back finds nothing, with
// no record that anything went wrong.
//
// That silent shape is exactly what stranded 1,737 v1 operation rows at "pending"
// (fixed 2026-08-22): a write nobody checked, failing quietly for months. An error
// here means the op fails and says why.
func ReporterSetResult(rep registry.Reporter, v any) error {
	rs, ok := rep.(registry.ResultSetter)
	if !ok {
		return fmt.Errorf("registry: reporter %T cannot persist results", rep)
	}
	return rs.SetResult(v)
}

// WithActorPermissions records the permission set the triggering request held
// (an API key's scopes already intersected with its account's roles), stored on
// the op row as ActorPermissions. It is set only from the verified request,
// never from params. An empty set is recorded as an empty set (a non-nil empty
// slice), not as no record: a request that held nothing caps its job at
// nothing.
func WithActorPermissions(perms []string) registry.EnqueueOption {
	return func(o *registry.EnqueueOptions) { o.ActorPermissions = append([]string{}, perms...) }
}

// WithActorAuthMethod records how the actor triggering the run was
// authenticated (an auth.Method string), stored on the op row as
// ActorAuthMethod.
func WithActorAuthMethod(method string) registry.EnqueueOption {
	return func(o *registry.EnqueueOptions) { o.ActorAuthMethod = method }
}

// ScanStandDownCheckpoint is the per-item check of a HEAD shell's ctx: it renews
// the hold's lease, or returns taskkit.ErrScanStandDownLost once the lease is
// gone, and in every case returns the context's cancellation cause.
func ScanStandDownCheckpoint(ctx context.Context) error {
	if err := beatHold(ctx); err != nil {
		return err
	}
	return context.Cause(ctx)
}

// beatHold is the hold's own Checkpoint, nil when ctx carries no hold.
func beatHold(ctx context.Context) error {
	if h, ok := ctx.Value(registry.ScanStandDownHoldKey{}).(interface{ Checkpoint() error }); ok {
		return h.Checkpoint()
	}
	return nil
}

// RunItems is taskkit.RunItems with HEAD's per-item gate before each item's
// clock starts: a metadata op running under a scan stand-down hold renews it per item, so a
// lost hold stops the item before its write rather than after it. A caller's
// own BeforeItem runs after it.
func RunItems[T any](ctx context.Context, r taskkit.ItemsReporter, items []T, fn func(ctx context.Context, item T) error, opts ...registry.RunItemsOptions) error {
	var opt registry.RunItemsOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	own := opt.BeforeItem
	opt.BeforeItem = func(ctx context.Context, label string) error {
		if err := beatHold(ctx); err != nil {
			return err
		}
		if own != nil {
			return own(ctx, label)
		}
		return nil
	}
	// runitems:sequential the options are the caller's, a HEAD run shell of a test
	return taskkit.RunItems(ctx, r, items, fn, opt)
}
