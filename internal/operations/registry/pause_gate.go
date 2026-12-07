// file: internal/operations/registry/pause_gate.go
// version: 1.1.0
// guid: 5e81c3f7-92a4-4d16-8b0e-6c7f2a91d340
// last-edited: 2026-12-07

package registry

import (
	"encoding/json"
	"sync"
	"time"
)

// Operator pause: HEAD's control to hold item dispatch across running ops
// (owner, 2026-09-20: "allow current tasks in the operation to complete and
// hold before assigning any new ones").
//
// RETIRED. The holding half was registry.RunItems' per-item Wait, deleted in
// F5-18 slice 5 with the batch runner's check; the pause and resume routes
// were deleted at the tasks flip. What stays is the persisted marker and the
// read model GET /operations/pause serves, until the gate is deleted with the
// registry.

// pauseSettingKey is the SettingsStore key holding the persisted marker. The
// pause survives a restart on purpose (owner choice): a reboot or a deploy must
// not silently resume work someone stopped. The guard against a forgotten pause
// is visibility, not a timeout — there is no holder process here whose death
// could clear it, so a lease like the stand-down's would fight the feature.
const pauseSettingKey = "registry.operations_paused"

// pauseMarker is the persisted form.
type pauseMarker struct {
	Paused   bool   `json:"paused"`
	Reason   string `json:"reason,omitempty"`
	By       string `json:"by,omitempty"`
	SinceUTC int64  `json:"since_unix_nano,omitempty"`
}

// pauseGate is the process-wide gate. The zero value is usable and unpaused.
type pauseGate struct {
	mu sync.Mutex
	// ch is non-nil exactly while paused. Waiters block on receive; Resume
	// closes it, releasing every waiter at once. A fresh channel is made on
	// each Pause so a resumed-then-repaused gate never reuses a closed one.
	ch     chan struct{}
	marker pauseMarker
}

// PauseState is the read model the API returns.
type PauseState struct {
	Paused bool      `json:"paused"`
	Reason string    `json:"reason,omitempty"`
	By     string    `json:"by,omitempty"`
	Since  time.Time `json:"since"`
	// Waiting is how many item dispatches are parked right now. Zero while
	// in-flight items are still draining, which is the normal first seconds of
	// a pause and NOT a sign the pause failed to take.
	Waiting int `json:"waiting"`
}

// waiting counts parked dispatches for the read model.
var pauseWaiting = struct {
	mu sync.Mutex
	n  int
}{}

// Pause holds item dispatch. Idempotent: pausing an already-paused gate updates
// the reason without disturbing existing waiters.
func (g *pauseGate) Pause(reason, by string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.marker = pauseMarker{Paused: true, Reason: reason, By: by, SinceUTC: time.Now().UnixNano()}
	if g.ch == nil {
		g.ch = make(chan struct{})
	}
}

// Resume releases every parked dispatch. Idempotent.
func (g *pauseGate) Resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ch != nil {
		close(g.ch)
		g.ch = nil
	}
	g.marker = pauseMarker{}
}

// IsPaused is the cheap check on the dispatch hot path.
func (g *pauseGate) IsPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ch != nil
}

// State returns the read model.
func (g *pauseGate) State() PauseState {
	g.mu.Lock()
	m := g.marker
	paused := g.ch != nil
	g.mu.Unlock()
	pauseWaiting.mu.Lock()
	n := pauseWaiting.n
	pauseWaiting.mu.Unlock()
	st := PauseState{Paused: paused, Reason: m.Reason, By: m.By, Waiting: n}
	if m.SinceUTC > 0 {
		st.Since = time.Unix(0, m.SinceUTC).UTC()
	}
	return st
}

// globalPauseGate is the process-wide instance. Nothing parks on it any more:
// registry.RunItems, which waited on it before each item, went with F5-18
// slice 5, and the pause and resume routes went with the tasks flip. It keeps
// the persisted state GET /operations/pause reports until the gate is deleted.
var globalPauseGate = &pauseGate{}

// PauseOperations records the pause and persists the marker. No work item
// waits on it (see globalPauseGate). The returned error is the PERSIST result only: the hold
// is always in effect when this returns.
func PauseOperations(reason, by string) error {
	globalPauseGate.Pause(reason, by)
	return persistPause()
}

// ResumeOperations releases the hold and clears the marker. The returned error
// is the persist result only; the hold is always released when this returns.
func ResumeOperations() error {
	globalPauseGate.Resume()
	return persistPause()
}

// OperationsPaused reports whether item dispatch is held.
func OperationsPaused() bool { return globalPauseGate.IsPaused() }

// OperationsPauseState returns the read model for the API.
func OperationsPauseState() PauseState { return globalPauseGate.State() }

// pauseStore is the persister, set once at wire time. Package-level for the
// same reason globalPauseGate is: the gate is reached from RunItems, a free
// function, and from an HTTP handler that holds no Registry pointer.
//
// Persistence is INSIDE Pause/Resume rather than a step the caller remembers.
// A pause that took effect in memory but was never written would resume itself
// at the next deploy with nobody the wiser, and this session deploys often.
var pauseStore struct {
	mu sync.Mutex
	ss standDownPersister
}

// SetPauseStore wires persistence. Safe to call with nil (tests).
func SetPauseStore(ss standDownPersister) {
	pauseStore.mu.Lock()
	pauseStore.ss = ss
	pauseStore.mu.Unlock()
}

// persistPause writes the marker. Errors are returned for logging but never
// block the in-memory state change: the operator asked for a hold, and they get
// one even if the marker cannot be written.
func persistPause() error {
	pauseStore.mu.Lock()
	ss := pauseStore.ss
	pauseStore.mu.Unlock()
	if ss == nil {
		return nil
	}
	st := globalPauseGate.State()
	m := pauseMarker{Paused: st.Paused, Reason: st.Reason, By: st.By}
	if !st.Since.IsZero() {
		m.SinceUTC = st.Since.UnixNano()
	}
	blob, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return ss.SetSetting(pauseSettingKey, string(blob), "json", false)
}

// RestorePauseState re-applies a persisted pause at boot.
//
// A pause MUST survive a restart. Prod is deployed often, and a deploy that
// silently resumed everything an operator had stopped would be a trap: they
// would have no reason to re-check, and the work would be running again.
func RestorePauseState(ss standDownPersister) (bool, error) {
	if ss == nil {
		return false, nil
	}
	s, err := ss.GetSetting(pauseSettingKey)
	if err != nil || s == nil || s.Value == "" {
		return false, err
	}
	var m pauseMarker
	if err := json.Unmarshal([]byte(s.Value), &m); err != nil {
		return false, err
	}
	if !m.Paused {
		return false, nil
	}
	globalPauseGate.mu.Lock()
	globalPauseGate.marker = m
	if globalPauseGate.ch == nil {
		globalPauseGate.ch = make(chan struct{})
	}
	globalPauseGate.mu.Unlock()
	return true, nil
}
