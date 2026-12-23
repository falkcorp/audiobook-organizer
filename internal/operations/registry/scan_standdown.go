// file: internal/operations/registry/scan_standdown.go
// guid: 8c1f2e6a-4b73-4d5e-9a12-7f0c3d94b6e1

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// scanStandDownDefID is the def whose runs a stand-down quiesces and blocks.
// The library scanner is the only op that walks and rewrites files under the
// library root while other work is in flight, so it is the one an apply op must
// stand down before touching those files.
const scanStandDownDefID = "library.scan"

// scanStandDownSettingKey is the SettingsStore key under which the persisted
// marker lives. A singleton: at most one marker exists at a time (the holders
// map may carry several holders, but they share one quiesced scan).
const scanStandDownSettingKey = "registry.scan_standdown"

// standDownPersister is the narrow slice of the settings store the stand-down
// marker needs. Kept local (rather than depending on the full
// database.SettingsStore, which also carries DeleteSetting) so the registry takes
// only the two methods it uses. *database.PebbleStore satisfies it in production.
type standDownPersister interface {
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, typ string) error
}

// defaultScanStandDownLease bounds how long a single acquisition holds the gate
// without a heartbeat renewal. It matches the op watchdog's ProgressTimeout so a
// holder that dies (its goroutine gone, no more heartbeats) cannot wedge the
// scanner paused: the lease lapses, the holder is reaped, and the scan resumes.
const defaultScanStandDownLease = 5 * time.Minute

// scanStandDown is the registry's in-memory coordination state for the scan
// stand-down control. Guarded by its own mutex, independent of Registry.mu, so
// acquiring the gate never contends with the dispatcher/worker hot path except
// where they call the cheap scanStandDownActive() check.
type scanStandDown struct {
	mu sync.Mutex
	// holders maps a holder opID to its lease expiry. A holder with an expired
	// lease is reaped (and treated as absent) the next time the map is scanned.
	holders map[string]time.Time
	// scanOpID is the opID of the library.scan run this stand-down quiesced, if
	// any. Cleared when the scan is re-queued; used to resume that exact run.
	scanOpID string
	// dropped holds library.scan runs the worker pickup gate dropped as
	// interrupted_quiesced while the gate was held (a scan claimed before the
	// holder arrived, picked up after). They are re-queued with scanOpID.
	dropped []string
	// lastPersist throttles the marker write RenewScanStandDown makes: holders
	// renew per item, and the marker only needs to be roughly current.
	lastPersist time.Time

	// Re-queue grace (2026-09-13). The owner applies metadata one book at a
	// time; each apply op stands the scan down, and the last release used to
	// re-queue the scan at once. The scan restarted, spent its whole startup
	// (a ~57s works load on production) and was canceled by the next click,
	// which waited for it to park: every click cost about a minute and the scan
	// never progressed. Now the last release starts a grace timer instead:
	// while graceActive, library.scan still does not dispatch (Gate 3.5 and
	// the pickup gate read scanStandDownActive), and an acquire during the
	// grace cancels it and returns at once because no scan is running.
	//
	// graceActive is NOT a holder: it has no lease, holds no marker and is
	// invisible to ScanStandDownValid/RenewScanStandDown. The marker is
	// cleared at the last release exactly as before, so a crash during the
	// grace leaves the scan row interrupted_quiesced with no marker, and the
	// startup resume sweep re-queues it (resumeAfterStartup).
	graceActive bool
	graceTimer  *time.Timer
	// graceEpoch invalidates a timer whose callback is already waiting on mu
	// when the grace is canceled or restarted.
	graceEpoch uint64

	// markerGen orders the persisted marker's writes. Every change to the
	// wanted marker bumps it under mu and captures it; the store write itself
	// runs after mu is released (see writeScanStandDownMarker). The marker
	// write is a synced SetSetting, and the dispatcher claim path and the
	// worker pickup take mu (scanStandDownActive), so holding mu across the
	// write stalled every op dispatch behind a disk sync on each release.
	markerGen uint64
	// markerMu serializes the marker's store writes. The dispatcher and the
	// worker never take it. Lock order: never take mu while holding markerMu.
	markerMu sync.Mutex
	// markerWritten is the newest generation written. Guarded by markerMu.
	markerWritten uint64
}

// maxScanStandDownGrace caps the re-queue grace whatever the configured
// value, so a mistyped setting cannot hold the library scan down for hours.
const maxScanStandDownGrace = 10 * time.Minute

// scanStandDownMarker is the persisted (JSON) form of an active stand-down. Its
// presence at boot means a holder died mid-apply: the in-memory gate is gone but
// the scan must NOT be auto-resumed over the holder's half-applied work.
type scanStandDownMarker struct {
	HolderOpID     string `json:"holder_op_id"`
	ScanOpID       string `json:"scan_op_id"`
	LeaseExpiryUTC int64  `json:"lease_expiry_unix_nano"`
}

// ErrScanCouldNotPark is what AcquireScanStandDown returns when the running
// library.scan ignored its cancel past the abandon grace and became a zombie: it
// may still be writing, so the caller does not get the gate, and waiting out the
// lease would not change that. A later acquire fails the same way until the
// goroutine returns.
var ErrScanCouldNotPark = errors.New("the library scan could not park: it ignored its cancel and was abandoned")

// AcquireScanStandDown makes the library scanner stand down for the caller.
//
// It (1) registers the caller as a gate holder with a lease and persists a
// marker, (2) cooperatively quiesces any running library.scan and BLOCKS until
// that scan's goroutine has actually parked (or ctx/lease deadline, or the
// registry abandons the goroutine: ErrScanCouldNotPark), and (3) returns a
// release closure. While any holder is registered, the dispatcher will
// not start a new library.scan (Gate 3.5) and a scan already claimed-but-not-yet
// -running is dropped as interrupted_quiesced at pickup.
//
// An acquire during the re-queue grace of an earlier holder cancels that grace
// and inherits its quiesced scan: nothing is running, so it returns without
// waiting, and the marker it persists names the inherited scan so a crash during
// this holder's work still defers that scan at boot.
//
// The returned release closure is idempotent. Call it (deferred) when the apply
// work is done: the last holder to release clears the marker and re-queues the
// quiesced scan from its checkpoint (after the grace, when one is configured).
//
// Lease semantics (fail-safe): a holder must renew via RenewScanStandDown on its
// progress heartbeat and must treat ScanStandDownValid()==false as a HARD ABORT
// of its remaining writes — a lapsed lease resumes the scanner, so continuing to
// write past it means concurrent writers with no gate.
func (r *Registry) AcquireScanStandDown(ctx context.Context, holderOpID, reason string) (func(), error) {
	if holderOpID == "" {
		return nil, fmt.Errorf("scan stand-down: empty holder opID")
	}
	lease := r.leaseTTL()
	expiry := r.standDownNow().Add(lease)

	// 1. Register the holder and persist the marker BEFORE quiescing, so a reboot
	//    during the quiesce is visible to the boot resume sweep. The marker names
	//    any scan already quiesced (by a live holder or a pending grace).
	r.scanGate.mu.Lock()
	r.scanGate.holders[holderOpID] = expiry
	r.cancelScanStandDownGraceLocked(holderOpID)
	inherited := r.scanGate.scanOpID
	mw := r.markerWriteLocked(false, holderOpID, inherited, expiry)
	r.scanGate.mu.Unlock()
	r.writeScanStandDownMarker(mw)

	r.logger.Info("registry: scan stand-down acquired",
		"holder_op_id", holderOpID, "reason", reason, "lease", lease)

	// 2. Quiesce a running library.scan, if one is in flight.
	scanOpID, scanHandle := r.findRunningScan()
	if scanHandle != nil {
		scanHandle.quiescing.Store(true)
		scanHandle.cancelIfActive()

		r.scanGate.mu.Lock()
		if prev := r.scanGate.scanOpID; prev != "" && prev != scanOpID {
			// Keep the earlier quiesced scan re-queueable too.
			r.scanGate.dropped = append(r.scanGate.dropped, prev)
		}
		r.scanGate.scanOpID = scanOpID
		mw := r.markerWriteLocked(false, holderOpID, scanOpID, expiry)
		r.scanGate.mu.Unlock()
		r.writeScanStandDownMarker(mw)

		r.logger.Info("registry: scan stand-down quiescing running scan; waiting for it to park",
			"holder_op_id", holderOpID, "scan_op_id", scanOpID)

		// 3. Wait for the scan goroutine to truly exit (parked chan closes at the
		//    real goroutine exit, incl. panic recovery). Bounded by ctx and lease,
		//    and ended early when executeRun abandons the goroutine.
		select {
		case <-scanHandle.parked:
			r.logger.Info("registry: scan parked for stand-down",
				"holder_op_id", holderOpID, "scan_op_id", scanOpID)
		case <-scanHandle.zombied:
			// Both channels are closed once an abandoned goroutine returns, so
			// look at parked again: a scan that has since exited is parked.
			select {
			case <-scanHandle.parked:
				r.logger.Info("registry: abandoned scan has exited; parked for stand-down",
					"holder_op_id", holderOpID, "scan_op_id", scanOpID)
			default:
				r.releaseScanStandDown(holderOpID)
				return nil, fmt.Errorf("scan stand-down: %w (scan op %s)", ErrScanCouldNotPark, scanOpID)
			}
		case <-ctx.Done():
			r.releaseScanStandDown(holderOpID)
			return nil, fmt.Errorf("scan stand-down: canceled while waiting for scan to park: %w", ctx.Err())
		case <-time.After(lease):
			r.releaseScanStandDown(holderOpID)
			return nil, fmt.Errorf("scan stand-down: scan did not park within %s", lease)
		}
	}

	var once sync.Once
	return func() { once.Do(func() { r.releaseScanStandDown(holderOpID) }) }, nil
}

// standDownNow is the clock for lease expiry (see Options.ScanStandDownNow).
func (r *Registry) standDownNow() time.Time {
	if r.scanStandDownNow != nil {
		return r.scanStandDownNow()
	}
	return time.Now()
}

// leaseTTL returns the configured stand-down lease, or the default when unset.
func (r *Registry) leaseTTL() time.Duration {
	if r.scanStandDownLease > 0 {
		return r.scanStandDownLease
	}
	return defaultScanStandDownLease
}

// scanStandDownGraceFor returns the re-queue grace to apply now: the live
// func when one is installed, else Options.ScanStandDownGrace. Negative reads
// as zero (no grace).
func (r *Registry) scanStandDownGraceFor() time.Duration {
	d := r.scanStandDownGrace
	if fn := r.scanStandDownGraceFn.Load(); fn != nil && *fn != nil {
		d = (*fn)()
	}
	if d < 0 {
		return 0
	}
	if d > maxScanStandDownGrace {
		return maxScanStandDownGrace
	}
	return d
}

// RenewScanStandDown extends the caller's lease. Callers renew on their progress
// heartbeat (the same signal the op watchdog reads). Returns false if the caller
// is no longer a registered holder (lease already reaped / released) — the caller
// must then abort its remaining writes. On false the holder's run fence is
// revoked too (revokeHolderFence), so every fenced writer of that run refuses
// from then on, not only the ones that read this return value.
func (r *Registry) RenewScanStandDown(holderOpID string) bool {
	r.scanGate.mu.Lock()
	prev, ok := r.scanGate.holders[holderOpID]
	if !ok {
		r.scanGate.mu.Unlock()
		r.revokeHolderFence(holderOpID)
		return false
	}
	// A lapsed lease is lost even if nothing has reaped it yet: the dispatcher
	// may already have started a scan on the strength of that expiry, so a
	// late renewal must not resurrect it.
	if r.standDownNow().After(prev) {
		delete(r.scanGate.holders, holderOpID)
		r.scanGate.mu.Unlock()
		r.revokeHolderFence(holderOpID)
		return false
	}
	expiry := r.standDownNow().Add(r.leaseTTL())
	r.scanGate.holders[holderOpID] = expiry
	// Refresh the persisted lease so a reboot after a renewal carries the newer
	// expiry (best-effort; marker persistence is a hardening, not the hot path).
	// At most once a second: holders renew per item, and a marker a second
	// behind a 5m lease loses nothing. Written after mu is released.
	var mw scanStandDownMarkerWrite
	persist := false
	if now := r.standDownNow(); now.Sub(r.scanGate.lastPersist) >= time.Second {
		r.scanGate.lastPersist = now
		mw = r.markerWriteLocked(false, holderOpID, r.scanGate.scanOpID, expiry)
		persist = true
	}
	r.scanGate.mu.Unlock()
	if persist {
		r.writeScanStandDownMarker(mw)
	}
	return true
}

// revokeHolderFence revokes the run fence of a stand-down holder whose lease is
// lapsed or missing. A holder id that names no run in this registry (a test
// holder, a non-op caller) has nothing to revoke.
//
// Lock order: called with scanGate.mu RELEASED. The dispatcher's claim block
// holds r.mu and then takes scanGate.mu (scanStandDownActive), so taking r.mu
// while holding scanGate.mu would invert that order.
func (r *Registry) revokeHolderFence(holderOpID string) {
	r.mu.RLock()
	h := r.running[holderOpID]
	r.mu.RUnlock()
	if h != nil {
		h.fence.revoke()
	}
}

// ScanStandDownValid reports whether the caller still holds a live (unexpired)
// gate. A holder MUST check this before each write batch and abort if false: a
// lapsed lease means the scanner has been (or is about to be) resumed.
func (r *Registry) ScanStandDownValid(holderOpID string) bool {
	r.scanGate.mu.Lock()
	defer r.scanGate.mu.Unlock()
	expiry, ok := r.scanGate.holders[holderOpID]
	return ok && r.standDownNow().Before(expiry)
}

// releaseScanStandDown removes a holder. When it was the last live holder it
// clears the persisted marker and either re-queues the quiesced scan(s) from
// their checkpoint at once (no grace configured, or shutting down) or starts the
// re-queue grace, whose timer re-queues them unless another acquire cancels it
// first. Idempotent for a given holder via the AcquireScanStandDown once.
func (r *Registry) releaseScanStandDown(holderOpID string) {
	grace := r.scanStandDownGraceFor()
	deferToGrace := grace > 0 && !r.shuttingDown.Load()

	r.scanGate.mu.Lock()
	delete(r.scanGate.holders, holderOpID)
	live := r.liveHoldersLocked()
	var scanOpID string
	var dropped []string
	var clearMarker scanStandDownMarkerWrite
	if live == 0 {
		// Last holder out: its work is done, so the marker goes. The clear is
		// decided here under mu but written after unlock, ordered by marker
		// generation: an acquire racing this release either registered first
		// (live > 0, no clear) or bumps a newer generation after us, so its
		// marker wins whichever store write lands first.
		clearMarker = r.markerWriteLocked(true, "", "", time.Time{})
		if deferToGrace {
			r.startScanStandDownGraceLocked(grace)
		} else {
			scanOpID = r.scanGate.scanOpID
			r.scanGate.scanOpID = ""
			dropped, r.scanGate.dropped = r.scanGate.dropped, nil
		}
	}
	r.scanGate.mu.Unlock()
	if live == 0 {
		// Before any re-queue below, so a resumed scan never runs while a
		// stale marker could still defer it at boot.
		r.writeScanStandDownMarker(clearMarker)
	}

	r.logger.Info("registry: scan stand-down released",
		"holder_op_id", holderOpID, "remaining_holders", live)

	if live > 0 {
		// Other holders remain; keep the scanner down.
		return
	}
	if deferToGrace {
		r.logger.Info("registry: scan stand-down re-queue deferred for grace",
			"grace", grace, "holder_op_id", holderOpID)
		return
	}
	r.resumeStoodDownScans(scanOpID, dropped)
}

// startScanStandDownGraceLocked arms the re-queue grace timer. Caller holds
// r.scanGate.mu.
func (r *Registry) startScanStandDownGraceLocked(grace time.Duration) {
	if r.scanGate.graceTimer != nil {
		r.scanGate.graceTimer.Stop()
	}
	r.scanGate.graceActive = true
	r.scanGate.graceEpoch++
	epoch := r.scanGate.graceEpoch
	r.scanGate.graceTimer = time.AfterFunc(grace, func() { r.endScanStandDownGrace(epoch) })
}

// cancelScanStandDownGraceLocked ends a pending grace because a new holder
// arrived: the quiesced scan stays parked (scanOpID/dropped are kept for that
// holder's own last release). Caller holds r.scanGate.mu.
func (r *Registry) cancelScanStandDownGraceLocked(holderOpID string) {
	if !r.scanGate.graceActive {
		return
	}
	r.scanGate.graceActive = false
	r.scanGate.graceEpoch++
	if r.scanGate.graceTimer != nil {
		r.scanGate.graceTimer.Stop()
		r.scanGate.graceTimer = nil
	}
	r.logger.Info("registry: scan stand-down grace canceled by a new holder; scan stays parked",
		"holder_op_id", holderOpID, "scan_op_id", r.scanGate.scanOpID)
}

// endScanStandDownGrace is the grace timer's callback: the grace elapsed with no
// new holder, so re-queue the quiesced scan(s) now.
func (r *Registry) endScanStandDownGrace(epoch uint64) {
	r.scanGate.mu.Lock()
	if !r.scanGate.graceActive || r.scanGate.graceEpoch != epoch {
		r.scanGate.mu.Unlock()
		return
	}
	r.scanGate.graceActive = false
	r.scanGate.graceTimer = nil
	if r.liveHoldersLocked() > 0 {
		// Unreachable while every acquire cancels the grace, kept as a guard:
		// a live holder's own last release re-queues the scan.
		r.scanGate.mu.Unlock()
		return
	}
	scanOpID := r.scanGate.scanOpID
	r.scanGate.scanOpID = ""
	dropped := r.scanGate.dropped
	r.scanGate.dropped = nil
	r.scanGate.mu.Unlock()

	if r.shuttingDown.Load() {
		// The rows stay interrupted_quiesced (no marker); startup resumes them.
		return
	}
	r.logger.Info("registry: scan stand-down grace elapsed; re-queuing quiesced scan",
		"scan_op_id", scanOpID, "dropped", len(dropped))
	r.resumeStoodDownScans(scanOpID, dropped)
}

// stopScanStandDownGrace cancels a pending grace for Shutdown without
// re-queuing anything: a timer firing into a closing store is the "pebble:
// closed" class. The quiesced rows stay interrupted_quiesced for the startup
// resume sweep.
func (r *Registry) stopScanStandDownGrace() {
	r.scanGate.mu.Lock()
	defer r.scanGate.mu.Unlock()
	if !r.scanGate.graceActive {
		return
	}
	r.scanGate.graceActive = false
	r.scanGate.graceEpoch++
	if r.scanGate.graceTimer != nil {
		r.scanGate.graceTimer.Stop()
		r.scanGate.graceTimer = nil
	}
	r.logger.Info("registry: shutdown during scan stand-down grace; the quiesced scan resumes at next startup",
		"scan_op_id", r.scanGate.scanOpID)
}

// resumeStoodDownScans re-queues the quiesced scan and any dropped ones, then
// wakes the dispatcher (which also dispatches a scan Gate 3.5 held back).
func (r *Registry) resumeStoodDownScans(scanOpID string, dropped []string) {
	if scanOpID != "" {
		r.resumeQuiescedOp(scanOpID)
	}
	for _, id := range dropped {
		if id != scanOpID {
			r.resumeQuiescedOp(id)
		}
	}
	r.pingDispatch()
}

// resumeDroppedScanOnRelease is called by the worker pickup gate AFTER it has
// recorded a dropped scan as interrupted_quiesced. If the gate is still held (a
// live holder or a pending grace) the scan joins scanGate.dropped and the
// holder's last release or the grace timer re-queues it. If the gate cleared
// while the status was being written, that clear has already run and saw
// nothing to resume, so the scan is re-queued here. Both branches decide under
// scanGate.mu, which releaseScanStandDown and endScanStandDownGrace also take,
// so exactly one of them re-queues the scan.
func (r *Registry) resumeDroppedScanOnRelease(scanOpID string) {
	r.scanGate.mu.Lock()
	if r.liveHoldersLocked() > 0 || r.scanGate.graceActive {
		r.scanGate.dropped = append(r.scanGate.dropped, scanOpID)
		r.scanGate.mu.Unlock()
		return
	}
	r.scanGate.mu.Unlock()
	r.resumeQuiescedOp(scanOpID)
	r.pingDispatch()
}

// scanStandDownActive reports whether library.scan must not start: a holder
// holds the gate, or the re-queue grace after the last release is pending.
// Reaps expired leases as a side effect. Cheap enough for the dispatcher to
// call per candidate (it is only taken for library.scan rows in practice).
// Lease checks (ScanStandDownValid, RenewScanStandDown) read the holders map
// directly and are not affected by the grace.
func (r *Registry) scanStandDownActive() bool {
	r.scanGate.mu.Lock()
	defer r.scanGate.mu.Unlock()
	return r.liveHoldersLocked() > 0 || r.scanGate.graceActive
}

// liveHoldersLocked returns the number of holders with unexpired leases, reaping
// expired ones. Caller must hold r.scanGate.mu.
func (r *Registry) liveHoldersLocked() int {
	now := r.standDownNow()
	n := 0
	for holder, expiry := range r.scanGate.holders {
		if now.After(expiry) {
			delete(r.scanGate.holders, holder)
			r.logger.Warn("registry: scan stand-down lease expired; reaping holder",
				"holder_op_id", holder)
			continue
		}
		n++
	}
	return n
}

// findRunningScan returns the opID and handle of a currently-RUNNING library.scan
// (full handle with a live cancel), or ("", nil). A zombie scan is still
// returned on purpose: its goroutine may still be writing, so a stand-down must
// not treat it as absent; its closed zombied channel makes the acquire fail with
// ErrScanCouldNotPark until the goroutine's true exit. Dispatcher stub handles (nil
// cancel) are skipped: a scan claimed-but-not-yet-running has no goroutine to
// wait on and is instead dropped at pickup by the executeRun gate check.
func (r *Registry) findRunningScan() (string, *runHandle) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for opID, h := range r.running {
		if h != nil && h.defID == scanStandDownDefID && h.cancel != nil {
			return opID, h
		}
	}
	return "", nil
}

// --- persistence (best-effort; nil store => in-memory only) ---

// scanStandDownMarkerWrite is one wanted state of the persisted marker,
// captured under scanGate.mu (markerWriteLocked) and written after it is
// released (writeScanStandDownMarker).
type scanStandDownMarkerWrite struct {
	gen        uint64
	clear      bool
	holderOpID string
	scanOpID   string
	expiry     time.Time
}

// markerWriteLocked records a new wanted marker state and returns it for
// writeScanStandDownMarker. Caller holds r.scanGate.mu.
func (r *Registry) markerWriteLocked(clear bool, holderOpID, scanOpID string, expiry time.Time) scanStandDownMarkerWrite {
	r.scanGate.markerGen++
	return scanStandDownMarkerWrite{
		gen: r.scanGate.markerGen, clear: clear,
		holderOpID: holderOpID, scanOpID: scanOpID, expiry: expiry,
	}
}

// writeScanStandDownMarker writes w unless a newer generation has already been
// written, so the store always ends at the newest state decided under
// scanGate.mu however the writers interleave. Caller must NOT hold
// scanGate.mu: the write is a synced store Set.
func (r *Registry) writeScanStandDownMarker(w scanStandDownMarkerWrite) {
	r.scanGate.markerMu.Lock()
	defer r.scanGate.markerMu.Unlock()
	if w.gen <= r.scanGate.markerWritten {
		return
	}
	r.scanGate.markerWritten = w.gen
	if w.clear {
		r.clearScanStandDown()
		return
	}
	r.persistScanStandDown(w.holderOpID, w.scanOpID, w.expiry)
}

// persistScanStandDown, clearScanStandDown and readScanStandDownMarker read
// r.scanStandDownStore WITHOUT taking r.mu. This is deliberate and required: the
// dispatcher claim block calls scanStandDownActive() (which takes scanGate.mu)
// while holding r.mu, and the marker writers run under scanGate.markerMu
// (writeScanStandDownMarker) — taking r.mu here too would add a lock the
// dispatcher already holds. The lockless read is safe because scanStandDownStore is set once via
// SetScanStandDownStore BEFORE Start() (same set-once-before-Start contract as
// depBookStore/runContextDecorator); Start()'s goroutine launch is the
// happens-before edge that publishes it.
func (r *Registry) persistScanStandDown(holderOpID, scanOpID string, expiry time.Time) {
	ss := r.scanStandDownStore
	if ss == nil {
		return
	}
	blob, err := json.Marshal(scanStandDownMarker{
		HolderOpID:     holderOpID,
		ScanOpID:       scanOpID,
		LeaseExpiryUTC: expiry.UnixNano(),
	})
	if err != nil {
		r.logger.Warn("registry: failed to marshal scan stand-down marker", "error", err)
		return
	}
	if err := ss.SetSetting(scanStandDownSettingKey, string(blob), "json"); err != nil {
		r.logger.Warn("registry: failed to persist scan stand-down marker", "error", err)
	}
}

func (r *Registry) clearScanStandDown() {
	ss := r.scanStandDownStore // lockless: see persistScanStandDown's note
	if ss == nil {
		return
	}
	// Empty value is our cleared sentinel (readScanStandDownMarker treats a blank
	// or unparseable value as absent), avoiding a dependency on a DeleteSetting.
	if err := ss.SetSetting(scanStandDownSettingKey, "", "json"); err != nil {
		r.logger.Warn("registry: failed to clear scan stand-down marker", "error", err)
	}
}

// readScanStandDownMarker returns the persisted marker and true if one is present
// and parseable with a non-empty ScanOpID. A blank/absent/garbage value reads as
// (zero, false).
func (r *Registry) readScanStandDownMarker() (scanStandDownMarker, bool) {
	ss := r.scanStandDownStore // lockless: see persistScanStandDown's note
	if ss == nil {
		return scanStandDownMarker{}, false
	}
	row, err := ss.GetSetting(scanStandDownSettingKey)
	if err != nil || row == nil || row.Value == "" {
		return scanStandDownMarker{}, false
	}
	var m scanStandDownMarker
	if err := json.Unmarshal([]byte(row.Value), &m); err != nil || m.ScanOpID == "" {
		return scanStandDownMarker{}, false
	}
	return m, true
}
