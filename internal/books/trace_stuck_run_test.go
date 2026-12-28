// file: internal/books/trace_stuck_run_test.go
// guid: c201b91d-a064-4f26-a135-34824bb247c0

package books

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/tasks"
)

// Only a run core's watchdog stopped saves a trace: a cancel, a failure or a
// plain timeout is not a stuck process.
func TestTraceStuckRun_OnlyAWatchdogStopSavesATrace(t *testing.T) {
	traces := 0
	h := onStuckRun(func() { traces++ })
	for _, reason := range []string{"", "cancel", "timeout", "error"} {
		h(context.Background(), events.Envelope[tasks.RunPayload]{Payload: tasks.RunPayload{ID: "r", Reason: reason}})
	}
	if traces != 0 {
		t.Fatalf("%d traces for runs the watchdog did not stop", traces)
	}
	h(context.Background(), events.Envelope[tasks.RunPayload]{Payload: tasks.RunPayload{ID: "r", Reason: tasks.ReasonWatchdog}})
	if traces != 1 {
		t.Fatalf("%d traces for a stuck run, want 1", traces)
	}
}
