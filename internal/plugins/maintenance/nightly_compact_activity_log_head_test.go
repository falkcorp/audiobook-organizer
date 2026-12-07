// file: internal/plugins/maintenance/nightly_compact_activity_log_head_test.go
// version: 1.0.0
// guid: 52b3b8a7-dc09-43f6-9979-05c538baede6
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// nightlyCompactActivityLogDef compacts every activity entry from before the
// kept days into daily digests (owner decision
// 2026-09-13: keep only today in full detail).
//
// SAME STORE PASS AS THE MANUAL OP. It computes a different cutoff and then
// calls CompactActivityEntries, the same store pass the manual
// compact-activity-log op makes, and records the per-chunk liveness and the
// persisted result the way that op does. The record step is a copy of the
// manual op's compactAndRecord body, inlined in nightlyCompactActivityLogCore:
// once F5-08's group-neutral compactAndRecordCore has merged, this core calls it
// and the copy goes (seams.d/F5-11.md names the follow-up). The store pass
// itself exists once.
//
// SCHEDULE. The Schedule field below is documentation and the EnqueueOp
// dedupe arm only: nothing evaluates OperationDef.Schedule as a timer (the
// cron evaluator in internal/scheduler/cron.go runs only native ops.Schedule
// declarations; the v3 defs view lists this string as "disabled" unless a
// task drives it). The run is driven by the nightly_activity_compaction task in
// internal/scheduler/tasks.go, which fires at 00:10 server-local time via the
// scheduler's DailyAt trigger (internal/scheduler/daily_at.go), matching the
// "10 0 * * *" below. Because the cutoff is recomputed from the clock
// when the op RUNS, the firing time changes only how stale the oldest full-
// detail entry can get, never what is kept: today is never compacted.
//
// TIMEOUT 6h, like the manual op: a production backlog of ~5.9M rows drains at
// ~10k rows/min, so the first nights are catch-up nights. Each chunk commits
// atomically (CompactByDay), so a run cut off by the timeout
// leaves nothing half-done and the next night resumes from the data; a run cut
// off by a restart re-runs from the start and continues from the data the same way.
//
// CONCURRENCY. Shares the cleanup-activity-log key with the manual op and the
// midnight cleanup, so no two of them ever touch activity rows at once.
func (p *Plugin) nightlyCompactActivityLogDef() sdk.OperationDef {
	sched := "10 0 * * *" // documentation only; the scheduler's DailyAt "00:10" is what fires it
	return sdk.OperationDef{
		ID:              NightlyCompactActivityLogDefID,
		Liveness:        sdk.LivenessManual,
		ProgressTimeout: 20 * time.Minute, // same reason as compactActivityLogDef
		Plugin:          "maintenance",
		DisplayName:     "Nightly activity compaction (00:10 local)",
		Description:     nightlyCompactActivityLogHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-activity-log",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         6 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runNightlyCompactActivityLog,
	}
}

func (p *Plugin) runNightlyCompactActivityLog(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := nightlyCompactActivityLogEnv{
		t6g6Env:  t6g6HeadEnv(reporter, true),
		Writer:   t6g6HeadWriter{deps: p.deps},
		KeepDays: p.deps.ActivityLogFullDetailDays,
	}
	_, err := nightlyCompactActivityLogCore(ctx, env)
	return err
}
