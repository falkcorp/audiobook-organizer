// file: internal/books/tasks_on_core.go
// version: 0.2.0
// guid: 9d3f6a1c-4e72-4b08-b5c9-1a7e3d8f2c64
// last-edited: 2026-12-06

package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/mediacore/tasks"
)

// errRetiredDef is the forward's refusal of a HEAD def the flip retired: its
// kind is history only, and starting it would start nothing.
var errRetiredDef = errors.New("books: the operation is retired under the tasks flip")

// startOnCore is HEAD's op registry's forward under the tasks flip
// (server.WithTasksOnCore): a HEAD caller's EnqueueOp starts the def's native
// kind through the module's task client. The kind, mode and plan reference are
// M4's mapping of a stored run (kindrename.Resolve, then Target.ForRun), so a
// launch now lands on the kind its imported history carries.
//
// The client stamps the actor itself: the request's principal when the call
// serves a request, the module's system actor otherwise. The executor then
// applies the kind's own Perms, Dedupe, Debounce and Requires; HEAD's
// precondition, batching and dedupe are not consulted. EnqueueOptions' parent
// is not carried: a HEAD op ID names no core run, and a native run enqueues its
// children through RC.Enqueue.
//
// A bridge inside the F5-18 flip: step 4 rewires each EnqueueOp caller to core
// and deletes this with HEAD's registry.
func startOnCore(client func() tasks.Client) registry.StartForward {
	return func(ctx context.Context, defID string, params json.RawMessage, o registry.EnqueueOptions) (string, error) {
		tg, err := kindrename.Resolve(defID)
		if err != nil {
			return "", fmt.Errorf("books: start %s on core: %w", defID, err)
		}
		if tg.Rule == kindrename.RuleRetired {
			return "", fmt.Errorf("%w: %s", errRetiredDef, defID)
		}
		rt, err := tg.ForRun(params)
		if err != nil {
			return "", fmt.Errorf("books: start %s on core: %w", defID, err)
		}
		mode := tasks.ModeRequestLive
		if rt.Mode == tasks.ModePreview {
			mode = tasks.ModeRequestPreview
		}
		params, apply, err := withoutModeKeys(params)
		if err != nil {
			return "", fmt.Errorf("books: start %s on core: %w", defID, err)
		}
		if apply != nil {
			// HEAD's apply-style ops: apply=false (Go's zero, always serialised
			// by their callers) is a preview.
			mode = tasks.ModeRequestPreview
			if *apply {
				mode = tasks.ModeRequestLive
			}
		}
		c := client()
		if c == nil {
			return "", fmt.Errorf("books: start %s on core: %w", defID, errNoTaskClient)
		}
		ref, err := c.Start(ctx, rt.Kind, tasks.StartRequest{
			Mode:    mode,
			Params:  params,
			PlanRef: rt.PlanRef,
			Trigger: tasks.TriggerManual,
			// The HEAD route this def's one request caller is (route_starts.go):
			// the start is judged on that route's gate, not the kind's Start plus
			// the floor. Outside a request the executor drops it.
			Route: routeArmForDef(defID, rt.Kind),
		})
		if err != nil {
			return "", fmt.Errorf("books: start %s (%s) on core: %w", defID, rt.Kind, err)
		}
		return string(ref.ID), nil
	}
}

// modeKeys are the params keys HEAD read the run's mode from. Every native
// kind refuses them (its mode is the start request's), so the forward turns
// them into the request's mode and strips them.
var modeKeys = []string{"dry_run", "dryRun", "apply"}

// withoutModeKeys returns params without HEAD's mode keys (matched
// case-insensitively, as encoding/json and the native decoders match them),
// and the apply value when params carried one. Params that are not a JSON
// object are returned as they are: the kind's decoder judges them.
func withoutModeKeys(params json.RawMessage) (json.RawMessage, *bool, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(params, &obj) != nil || obj == nil {
		return params, nil, nil
	}
	var apply *bool
	changed := false
	for k, v := range obj {
		for _, mk := range modeKeys {
			if !strings.EqualFold(k, mk) {
				continue
			}
			if strings.EqualFold(mk, "apply") {
				var b bool
				if err := json.Unmarshal(v, &b); err != nil {
					return nil, nil, fmt.Errorf("params %q is not a boolean: %w", k, err)
				}
				apply = &b
			}
			delete(obj, k)
			changed = true
		}
	}
	if !changed {
		return params, nil, nil
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, nil, err
	}
	return out, apply, nil
}

// errNoTaskClient: the kernel bound no task client (Deps.Tasks is nil).
var errNoTaskClient = errors.New("no task client is bound")
