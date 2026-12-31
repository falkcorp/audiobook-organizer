// file: core/internal/executor/window_queue_test.go
// guid: eff86cc9-0ec9-4f47-81de-30dda6b801fb

package executor

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// A start that asks for the window is stored and waits: it survives a restart,
// takes no start that should run now, and runs once the window releases it. The
// backup holds it then, though a person made the start.
func TestStartForWindow_WaitsUntilReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defs := []tasks.Definition{
			taskDef(string(tasks.WindowNightly), okBody),
			taskDef(ordinaryKind, okBody),
			taskDef(backupKind, sleepBody(time.Hour), guaranteed),
		}
		h := newHarness(t, defs, synctestConfig)
		id := h.start(ordinaryKind, tasks.StartRequest{Window: "nightly"})
		h.stays(id, tasks.StateQueued, 3*time.Second)
		if v := h.viewOf(id); v.Deferred != deferWindow {
			t.Fatalf("deferred %q, want %q", v.Deferred, deferWindow)
		}
		if again := h.start(ordinaryKind, tasks.StartRequest{Window: "nightly"}); again != id {
			t.Error("the same start for the same window made a second run")
		}
		now := h.start(ordinaryKind, tasks.StartRequest{})
		if now == id {
			t.Fatal("a start for now folded into the one that waits for the night")
		}
		h.waitState(now, tasks.StateSucceeded)

		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		h = h.reboot(defs, synctestConfig)
		h.stays(id, tasks.StateQueued, 3*time.Second)
		waiting := h.e.WaitingForWindow(context.Background(), "nightly")
		if len(waiting) != 1 || waiting[0].ID != id {
			t.Fatalf("waiting for the window: %+v", waiting)
		}
		h.waitState(h.start(backupKind, tasks.StartRequest{}), tasks.StateRunning)
		if err := h.e.ReleaseToWindow(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		h.stays(id, tasks.StateQueued, 3*time.Second)
		if v := h.viewOf(id); v.Deferred != deferGuarded {
			t.Errorf("deferred %q, want %q", v.Deferred, deferGuarded)
		}
		time.Sleep(time.Hour)
		h.waitState(id, tasks.StateSucceeded)
		if err := h.e.ReleaseToWindow(context.Background(), id); err == nil {
			t.Error("released a run that ended")
		}
	})
}

func TestStartForWindow_UnknownWindow(t *testing.T) {
	h := newHarness(t, []tasks.Definition{taskDef(ordinaryKind, okBody)}, nil)
	_, err := h.x.Start(asAll(), ordinaryKind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Window: "nightly"})
	if !errors.Is(err, tasks.ErrUnknownWindow) {
		t.Fatalf("err = %v", err)
	}
}
