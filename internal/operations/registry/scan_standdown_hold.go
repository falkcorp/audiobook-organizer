// file: internal/operations/registry/scan_standdown_hold.go
// guid: 3b7e91d4-0c52-4f6a-a8e3-6d2f1c9b5a07

package registry

import (
	"context"
	"errors"
)

// ErrScanStandDownLost reports that a holder's lease lapsed (no heartbeat inside
// the lease window) so the scanner may already be running again. The holder's
// context is canceled with this cause and its remaining writes are abandoned.
var ErrScanStandDownLost = errors.New("scan stand-down lease lost; remaining metadata writes abandoned")

// ScanStandDownGate is the slice of the registry an op needs to hold the scan
// stand-down. *Registry satisfies it, and so does every ScanController wrapper
// (the maintenance plugin's deps, *server.Server).
type ScanStandDownGate interface {
	AcquireScanStandDown(ctx context.Context, holderOpID, reason string) (release func(), err error)
	RenewScanStandDown(holderOpID string) bool
}

// LibraryScanRunning reports whether a library.scan is claimed or running. It
// is a read: it registers no holder, parks nothing and starts no grace timer.
// For long read-mostly ops that yield to a scan (acoustid.window-backfill)
// rather than holding the scan down for hours.
func (r *Registry) LibraryScanRunning() bool { return r.anyScanClaimed() }

// anyScanClaimed reports whether any library.scan handle, full or stub, is in
// r.running. A zombie scan counts: its goroutine is still a running scan, so
// a yielding op keeps yielding to it.
func (r *Registry) anyScanClaimed() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, h := range r.running {
		if h != nil && h.defID == scanStandDownDefID {
			return true
		}
	}
	return false
}

// ScanStandDownHoldKey is the context key a run's scan stand-down hold is
// stored under. Production stores none: a native kind excludes the scan through
// its own declaration (Common.NotWhile). The value of the HEAD run shells that
// live on in tests is internal/testutil/headops.ScanStandDownHold.
type ScanStandDownHoldKey struct{}

// ScanStandDownCheckpoint is the per-item check for code that only has the ctx.
// When ctx carries a hold it renews the lease and returns ErrScanStandDownLost
// once the lease is gone; in every case it returns the context's cancellation
// cause. Call it before each item's write: a lost hold must stop the loop before
// the next write, not after the batch.
func ScanStandDownCheckpoint(ctx context.Context) error {
	if err := beatHold(ctx); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return nil
}

// beatHold is the hold's own Checkpoint, nil when ctx carries no hold.
func beatHold(ctx context.Context) error {
	if h, ok := ctx.Value(ScanStandDownHoldKey{}).(interface{ Checkpoint() error }); ok {
		return h.Checkpoint()
	}
	return nil
}
