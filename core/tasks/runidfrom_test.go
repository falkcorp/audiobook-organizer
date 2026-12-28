// file: core/tasks/runidfrom_test.go
// guid: 7fdaa8b9-d861-4ee2-bbb1-1abee6e563aa

package tasks_test

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// Code a run reaches through a ctx-only seam can still name the run, also from a
// derived ctx; outside a run there is no ID.
func TestRunIDFrom(t *testing.T) {
	rc := taskstest.NewFakeRun(context.Background(), "demo.kind").RC()
	ctx, cancel := context.WithCancel(rc.Context())
	defer cancel()
	if got := tasks.RunIDFrom(ctx); got == "" || got != rc.RunID() {
		t.Errorf("RunIDFrom(run ctx) = %q, want %q", got, rc.RunID())
	}
	if got := tasks.RunIDFrom(context.Background()); got != "" {
		t.Errorf("RunIDFrom(Background) = %q, want none", got)
	}
}
