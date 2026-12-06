// file: internal/operations/registry/tasks_on_core_test.go
// version: 0.1.0
// guid: 7c1e4b9a-2d58-4f03-a6b7-3e9d0c5f8a21
// last-edited: 2026-12-06

package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// TestTasksOnCore_EnqueueForwardsAndWritesNothing: under SetTasksOnCore an
// enqueue reaches the forward with the canonical def ID, the params as JSON
// (a caller's own []byte JSON is sent as it is, not as a base64 string) and the
// caller's options, returns the forward's run ID, and writes no op row; Start
// writes no def row and starts nothing.
func TestTasksOnCore_EnqueueForwardsAndWritesNothing(t *testing.T) {
	r, store := newTestRegistry(t)
	if err := r.RegisterOp(makeValidDef("gotham.signal")); err != nil {
		t.Fatal(err)
	}
	if err := r.SetTasksOnCore(nil); !errors.Is(err, registry.ErrForwardRequired) {
		t.Fatalf("SetTasksOnCore(nil) = %v, want ErrForwardRequired", err)
	}
	type call struct {
		def    string
		params string
		actor  string
	}
	var calls []call
	if err := r.SetTasksOnCore(func(_ context.Context, defID string, params json.RawMessage, o registry.EnqueueOptions) (string, error) {
		calls = append(calls, call{defID, string(params), o.ActorUserID})
		return "run-batsignal", nil
	}); err != nil {
		t.Fatal(err)
	}
	if !r.TasksOnCore() {
		t.Fatal("TasksOnCore() = false after SetTasksOnCore")
	}
	r.Start(context.Background())
	t.Cleanup(func() { _ = r.Shutdown(context.Background()) })

	for _, tc := range []struct {
		params any
		want   string
	}{
		{nil, `{}`},
		{map[string]any{"rooftop": "east"}, `{"rooftop":"east"}`},
		{[]byte(`{"rooftop":"west"}`), `{"rooftop":"west"}`},
		{json.RawMessage(`{"rooftop":"north"}`), `{"rooftop":"north"}`},
	} {
		id, err := r.EnqueueOp(context.Background(), "gotham.signal", tc.params, registry.WithActor("gordon"))
		if err != nil || id != "run-batsignal" {
			t.Fatalf("EnqueueOp(%v) = %q, %v", tc.params, id, err)
		}
		got := calls[len(calls)-1]
		if got.def != "gotham.signal" || got.params != tc.want || got.actor != "gordon" {
			t.Errorf("forward saw %+v, want def gotham.signal, params %s, actor gordon", got, tc.want)
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.ops) != 0 || len(store.defs) != 0 {
		t.Errorf("the forwarder wrote %d op rows and %d def rows; it writes none", len(store.ops), len(store.defs))
	}
}

// TestTasksOnCore_UnknownDefIsRefusedBeforeTheForward: an unregistered def ID
// is the registry's own refusal, as without the forward.
func TestTasksOnCore_UnknownDefIsRefusedBeforeTheForward(t *testing.T) {
	r, _ := newTestRegistry(t)
	called := false
	if err := r.SetTasksOnCore(func(context.Context, string, json.RawMessage, registry.EnqueueOptions) (string, error) {
		called = true
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.EnqueueOp(context.Background(), "arkham.unknown", nil); err == nil || called {
		t.Fatalf("EnqueueOp of an unknown def = %v, forward called %v; want the registry's refusal and no call", err, called)
	}
}
