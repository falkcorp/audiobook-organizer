// file: internal/operations/registry/tasks_on_core.go
// version: 0.1.0
// guid: 5b0e7c2a-91d4-4f36-8a7e-2c4d6f8b1e93
// last-edited: 2026-12-06

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// StartForward starts the native kind of HEAD def defID through core's task
// executor and returns the run's ID ("" when the start was debounced, as
// EnqueueOp returns for a batchable op). params are the bytes EnqueueOp would
// have stored; o are the caller's enqueue options.
type StartForward func(ctx context.Context, defID string, params json.RawMessage, o EnqueueOptions) (string, error)

// ErrForwardRequired is SetTasksOnCore's refusal of a nil forward.
var ErrForwardRequired = errors.New("registry: SetTasksOnCore needs a forward")

// SetTasksOnCore makes the registry a forwarder for the F5-18 tasks flip:
// core's executor owns every run and HEAD's op families are retired claims,
// so a HEAD caller's EnqueueOp (a launch route, an event subscriber) starts
// the def's native kind through fwd, and Start runs nothing. Call once, before
// Start.
//
// A bridge inside the F5-18 flip: step 4 rewires each caller to core and
// deletes this package with it.
func (r *Registry) SetTasksOnCore(fwd StartForward) error {
	if fwd == nil {
		return ErrForwardRequired
	}
	r.onCore.Store(&fwd)
	return nil
}

// TasksOnCore reports whether SetTasksOnCore made this registry a forwarder.
func (r *Registry) TasksOnCore() bool { return r.onCore.Load() != nil }

// TasksOnCoreForward is the forward SetTasksOnCore installed, nil when there is
// none: a test wraps it to see what a HEAD caller started.
func (r *Registry) TasksOnCoreForward() StartForward {
	if fwd := r.onCore.Load(); fwd != nil {
		return *fwd
	}
	return nil
}

// enqueueOnCore is EnqueueOp under SetTasksOnCore. defID is canonical. The
// def's own start precondition, batching, param merging and dedupe are HEAD
// engine behaviour: the native kind declares its own (Debounce, Dedupe,
// Requires), and the executor applies them.
func (r *Registry) enqueueOnCore(ctx context.Context, fwd StartForward, defID string, params any, opts []EnqueueOption) (string, error) {
	raw, err := forwardParams(params)
	if err != nil {
		return "", err
	}
	var o EnqueueOptions
	for _, opt := range opts {
		opt(&o)
	}
	return fwd(ctx, defID, raw, o)
}

// forwardParams is params as the JSON the kind decodes: "{}" for nil, the bytes
// themselves for json.RawMessage, and for []byte too when they are JSON (a
// caller that marshalled its params itself, the bulk write-back route:
// json.Marshal would send them as a base64 string, which the kind's decoder
// refuses). Anything else is marshalled.
func forwardParams(params any) (json.RawMessage, error) {
	switch p := params.(type) {
	case nil:
		return json.RawMessage("{}"), nil
	case json.RawMessage:
		if len(p) == 0 {
			return json.RawMessage("{}"), nil
		}
		return p, nil
	case []byte:
		if json.Valid(p) {
			return json.RawMessage(p), nil
		}
	}
	b, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("registry: marshal params: %w", err)
	}
	return b, nil
}
