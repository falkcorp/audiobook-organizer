// file: core/tasks/result_limit_test.go
// version: 0.1.0
// guid: d3a6f2b8-5e71-4c09-a842-17b9c0e4d653
// last-edited: 2026-11-28

package tasks_test

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// limitedHost is a run host that also implements the optional ResultLimiter.
type limitedHost struct {
	*taskstest.FakeRun
	n  int
	ok bool
}

func (h limitedHost) ResultLimit() (int, bool) { return h.n, h.ok }

// RC.ResultLimit reaches the host's optional capability and says "unknown"
// when the host lacks it, so RunHost needs no new method.
func TestRC_ResultLimit(t *testing.T) {
	plain := tasks.NewRC(taskstest.NewFakeRun(t.Context(), caseKind))
	if n, ok := plain.ResultLimit(); n != 0 || ok {
		t.Fatalf("a host without the capability gave (%d, %v), want (0, false)", n, ok)
	}
	rc := tasks.NewRC(limitedHost{FakeRun: taskstest.NewFakeRun(t.Context(), caseKind), n: 4 << 20, ok: true})
	if n, ok := rc.ResultLimit(); n != 4<<20 || !ok {
		t.Fatalf("a host with the capability gave (%d, %v), want (4194304, true)", n, ok)
	}
}
