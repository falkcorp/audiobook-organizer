// file: internal/operations/registry/pause_gate_test.go
// version: 2.0.0
// guid: c41a7b59-3e08-4d62-9f15-8a20d7c63e41
// last-edited: 2026-12-07

package registry_test

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// The gate no longer parks work items: registry.RunItems, the wrapper that ran
// it before each item, went with F5-18 slice 5. What stays is the pause state
// the banner reads, until the gate itself is deleted.

func resumeAfterTest(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { _ = registry.ResumeOperations() })
}

// TestPause_StateReportsReasonAndWhy covers the read model the banner uses.
func TestPause_StateReportsReasonAndWhy(t *testing.T) {
	resumeAfterTest(t)
	_ = registry.PauseOperations("deploying", "jdfalk")

	st := registry.OperationsPauseState()
	if !st.Paused {
		t.Fatal("state must report paused")
	}
	if st.Reason != "deploying" || st.By != "jdfalk" {
		t.Errorf("state lost the reason/by: %+v", st)
	}
	if st.Since.IsZero() {
		t.Error("state must carry a since timestamp for the banner")
	}

	_ = registry.ResumeOperations()
	if registry.OperationsPauseState().Paused {
		t.Error("resume must clear the state")
	}
}
