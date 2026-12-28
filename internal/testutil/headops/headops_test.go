// file: internal/testutil/headops/headops_test.go
// guid: c6e81c79-f0d8-47dc-b3bc-64414709f6a2

package headops

import (
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// A reporter that cannot persist results must not silently drop them: the
// result is the operation's entire output.
func TestReporterSetResult_UnsupportedReporterErrors(t *testing.T) {
	if err := ReporterSetResult(struct{ registry.Reporter }{}, map[string]int{"x": 1}); err == nil {
		t.Fatal("a reporter without SetResult reported success")
	}
}

type touchReporter struct {
	registry.Reporter
	touches int
}

func (r *touchReporter) TouchLiveness() { r.touches++ }

// The stand-down wrapper must forward the liveness stamp or ops under a hold
// would heartbeat into nothing. hold is nil: forwarding must not touch the lease.
func TestStandDownReporter_ForwardsTouchLiveness(t *testing.T) {
	rep := &touchReporter{}
	taskkit.TouchLiveness(&standDownReporter{Reporter: rep})
	if rep.touches != 1 {
		t.Fatalf("touches through standDownReporter = %d, want 1", rep.touches)
	}
}
