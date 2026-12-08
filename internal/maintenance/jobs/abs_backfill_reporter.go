// file: internal/maintenance/jobs/abs_backfill_reporter.go
// version: 1.0.1
// guid: c17b031b-c063-4d55-bdf7-7e01c4fe0969
// last-edited: 2026-12-07

package jobs

import (
	"runtime"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// BackfillConcurrency is the worker-pool size every ABS-sync backfill job in
// this package passes to taskkit.RunItems.
//
// It is a function, not a bare const, for two reasons: the value depends on the
// host (runtime.NumCPU()), and a test needs to read it to assert it is > 1.
// ItemsOptions.Concurrency treats 0 AND 1 as "sequential", and a sequential
// loop over tens of thousands of books doing per-item Pebble writes is the
// exact shape that stalled a dedup.full-scan run for 3+ hours at 100% CPU on a
// single core on 2026-07-05 (see CLAUDE.md's concurrency rule and
// docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md). The work
// here is local Pebble I/O — CPU/disk-bound, not network-bound — so NumCPU
// sizing applies rather than a small fixed network-politeness limit.
func BackfillConcurrency() int {
	if n := runtime.NumCPU(); n > 1 {
		return n
	}
	// A single-CPU host still gets 2 workers: the per-item cost is dominated by
	// Pebble commit latency, not CPU, so one in-flight write per core would
	// leave the store idle between batches — and returning 1 here would make
	// RunItems silently sequential.
	return 2
}

// absBackfillReporter bridges maintenance.ProgressReporter (the 3-method
// interface a MaintenanceJob's Run receives) to taskkit.ItemsReporter (what
// taskkit.RunItems reports to). Until F5-18 step 4b it bridged to HEAD's
// 7-method registry.Reporter, whose checkpoint, phase and trigger methods it
// answered with no-ops.
//
// The name is task-unique on purpose: several agents add helpers to this
// package in parallel, and a generically-named shared helper is a known
// post-merge collision source in this repo.
type absBackfillReporter struct {
	inner maintenance.ProgressReporter
}

var _ taskkit.ItemsReporter = (*absBackfillReporter)(nil)

// UpdateProgress ignores current/total: maintenance.ProgressReporter counts
// completions itself via SetTotal + Increment, and RunItems already calls this
// exactly once per completed item (monotonically, even in parallel mode).
func (r *absBackfillReporter) UpdateProgress(_, _ int, _ string) error {
	r.inner.Increment()
	return nil
}

// SetCurrentItem is dropped: a maintenance.ProgressReporter has no channel for
// the "currently working on" label.
func (r *absBackfillReporter) SetCurrentItem(_ string) {}
