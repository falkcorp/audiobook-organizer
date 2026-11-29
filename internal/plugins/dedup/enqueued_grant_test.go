// file: internal/plugins/dedup/enqueued_grant_test.go
// version: 0.1.0
// guid: 7d3a9e51-0c48-4b72-8f16-e2a5b70d9c34
// last-edited: 2026-11-28

package dedup

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// grantFor is the SystemStart reason each kind of the list carries, from the
// schedule hook given.
func grantFor(t *testing.T, sched func(tasks.Kind) *tasks.Schedule) map[tasks.Kind]string {
	t.Helper()
	out := map[tasks.Kind]string{}
	for _, d := range (&Plugin{}).Kinds(KindDeps{}, sched) {
		out[d.Kind()] = tasks.CommonOf(d).Perms.SystemStart
	}
	return out
}

// TestLabelRefinementChildren_CarryTheEnqueuedGrantOnlyWhileTheParentIsScheduled:
// rebuild-gold-labels and calibrate-composite are started only as children of
// label-refinement, and their Start asks for core:system.manage (the
// settings.manage expansion), which the books system actor cannot hold, so under
// a scheduled parent core's P7 requires them to carry the SystemStart grant (and
// refuses the child pair at boot without it). Nothing else of the list gains the
// reason, and with no schedule on the parent the children carry none: core would
// refuse an unused grant.
func TestLabelRefinementChildren_CarryTheEnqueuedGrantOnlyWhileTheParentIsScheduled(t *testing.T) {
	scheduledParent := func(k tasks.Kind) *tasks.Schedule {
		if k == labelRefinementKind {
			return &tasks.Schedule{}
		}
		return nil
	}
	got := grantFor(t, scheduledParent)
	children := map[tasks.Kind]bool{}
	for _, k := range labelRefinementChildKinds() {
		children[k] = true
	}
	if len(children) != 2 {
		t.Fatalf("label-refinement has %d child kinds, want 2", len(children))
	}
	for k, reason := range got {
		switch {
		case k == labelRefinementKind:
			if reason != taskkit.ScheduledStartReason {
				t.Errorf("%s: SystemStart %q, want the scheduled reason", k, reason)
			}
		case children[k]:
			if reason != taskkit.EnqueuedByScheduledReason {
				t.Errorf("%s: SystemStart %q, want EnqueuedByScheduledReason", k, reason)
			}
		case k == checkBookKind:
			// A Debounce kind: the executor's flush is its start (taskkit.SetDebounce).
			if reason != taskkit.DebouncedStartReason {
				t.Errorf("%s: SystemStart %q, want DebouncedStartReason", k, reason)
			}
		default:
			if reason != "" {
				t.Errorf("%s carries SystemStart %q although no scheduled kind enqueues it", k, reason)
			}
		}
	}
	for k := range children {
		if _, ok := got[k]; !ok {
			t.Errorf("child %s is not in the kind list", k)
		}
	}
	for k, reason := range grantFor(t, nil) {
		if k == checkBookKind {
			continue // carries its Debounce reason with or without a schedule hook
		}
		if reason != "" {
			t.Errorf("%s carries SystemStart %q with no schedule at all", k, reason)
		}
	}
}
