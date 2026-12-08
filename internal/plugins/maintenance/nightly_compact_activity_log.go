// file: internal/plugins/maintenance/nightly_compact_activity_log.go
// version: 1.4.3
// guid: 0b7e4d92-5c1a-4f38-9e26-d8a3f17c6b45
// last-edited: 2026-11-15

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// NightlyCompactActivityLogDefID is the def the nightly_activity_compaction
// scheduler task enqueues.
const NightlyCompactActivityLogDefID = "maintenance.nightly-compact-activity-log"

// nightlyCompactActivityLogHelp is the def's Description, which the native kind
// carries as its Help.
const nightlyCompactActivityLogHelp = "Collapses every activity entry from before the kept full-detail days (default: before today) into daily digests."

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

// nightlyNow is the op's clock. A variable so tests can pin "now" (including
// its location) without a clock interface on ServerDeps.
var nightlyNow = time.Now

func (p *Plugin) runNightlyCompactActivityLog(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := nightlyCompactActivityLogEnv{
		t6g6Env:  t6g6HeadEnv(reporter, true),
		Writer:   t6g6HeadWriter{deps: p.deps},
		KeepDays: p.deps.ActivityLogFullDetailDays,
	}
	_, err := nightlyCompactActivityLogCore(ctx, env)
	return err
}

// nightlyCompactActivityLogKind is rule R3's kind for the def above.
const nightlyCompactActivityLogKind = tasks.Kind("books." + NightlyCompactActivityLogDefID)

// nightlyCompactActivityLogWriter is the one write the op makes: the activity
// store's compaction pass.
type nightlyCompactActivityLogWriter interface {
	CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error)
}

// nightlyCompactActivityLogEnv is what the core takes from its shell.
type nightlyCompactActivityLogEnv struct {
	t6g6Env
	Writer nightlyCompactActivityLogWriter
	// KeepDays is the configured activity_log_full_detail_days.
	KeepDays func() int
}

// nightlyCompactActivityLogNative is the native kind. It compacts activity
// entries into daily digests, so it has no preview and refuses a Preview run.
func (p *Plugin) nightlyCompactActivityLogNative(deps t6g6Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g6Common(nightlyCompactActivityLogKind, sched)
	c.Title = "Nightly activity compaction (00:10 local)"
	c.Help = nightlyCompactActivityLogHelp
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResActivity)))
	// FromZero after a restart: each chunk folds and deletes its entries in one batch,
	// so the data is the cursor and a re-run continues where the cut-off run stopped.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.cleanup-activity-log")
	c.Timeout = 6 * time.Hour
	c.ProgressTimeout = 20 * time.Minute
	return tasks.Task(nightlyCompactActivityLogKind, tasks.TaskSpec[json.RawMessage, CompactActivityLogResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (CompactActivityLogResult, error) {
			if err := t6g6RefuseModeKeys(nightlyCompactActivityLogKind, raw); err != nil {
				return CompactActivityLogResult{}, err
			}
			if err := t6g6LiveOnly(rc, nightlyCompactActivityLogKind); err != nil {
				return CompactActivityLogResult{}, err
			}
			if err := t6g6NeedDep(nightlyCompactActivityLogKind, "ActivityLogFullDetailDays", deps.ActivityLogFullDetailDays != nil); err != nil {
				return CompactActivityLogResult{}, err
			}
			w, err := t6g6NewWriter(nightlyCompactActivityLogKind, deps, rc)
			if err != nil {
				return CompactActivityLogResult{}, err
			}
			env := nightlyCompactActivityLogEnv{
				t6g6Env:  t6g6NativeEnv(rc),
				Writer:   w,
				KeepDays: deps.ActivityLogFullDetailDays,
			}
			return nightlyCompactActivityLogCore(rc.Context(), env)
		},
	})
}

// nightlyCompactActivityLogCore is the body of runNightlyCompactActivityLog:
// the cutoff, then the compaction and the result record compactAndRecord makes
// for the manual op. The result comes back even when the compaction failed (a
// partial total is the record), and env.SetResult, when set, persists it.
func nightlyCompactActivityLogCore(ctx context.Context, env nightlyCompactActivityLogEnv) (CompactActivityLogResult, error) {
	keep := env.KeepDays()
	cutoff, err := nightlyCompactionCutoff(nightlyNow(), keep)
	if err != nil {
		return CompactActivityLogResult{}, err
	}
	startMsg := fmt.Sprintf("Nightly compaction: collapsing every activity entry before %s (local midnight, keeping %d full day(s) before today)",
		cutoff.Format(time.RFC3339), keep)
	const opName = "nightly-compact-activity-log"
	result, err := compactAndRecordCore(ctx, cutoff, startMsg, nightlyCompactRecordEnv{env: env})

	if env.SetResult != nil {
		if setErr := env.SetResult(result); setErr != nil {
			if err != nil {
				return result, fmt.Errorf("%s: %w (and persisting the result failed: %v)", opName, err, setErr)
			}
			return result, fmt.Errorf("%s: persist result: %w", opName, setErr)
		}
	}
	if err != nil {
		return result, fmt.Errorf("%s: %w", opName, err)
	}
	return result, nil
}

// nightlyCompactRecordEnv adapts the nightly env to compactRecordEnv, the
// interface F5-08's compactAndRecordCore takes. It defines all three methods
// itself: t6g6Env.Log and t6g6Env.Progress are func FIELDS, not methods, so
// embedding the env would not satisfy the interface, and the compaction write
// is the env's Writer.
type nightlyCompactRecordEnv struct {
	env nightlyCompactActivityLogEnv
}

func (e nightlyCompactRecordEnv) Log(level slog.Level, msg string, attrs ...slog.Attr) {
	e.env.Log(level, msg, attrs...)
}

func (e nightlyCompactRecordEnv) Progress(done, total int, msg string) {
	e.env.Progress(done, total, msg)
}

func (e nightlyCompactRecordEnv) CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error) {
	return e.env.Writer.CompactActivityEntries(ctx, cutoff, progress)
}

// nightlyCompactionCutoff returns the start of now's local calendar day, moved
// back keepDays local calendar days. Location comes from now, so the server's
// timezone governs.
//
// DST. The day is built with time.Date(y, m, d, 0, 0, 0, 0, loc) and moved with
// AddDate, both of which work in local calendar terms. Never Truncate(24h)
// (that is UTC midnight, wrong in any other zone) and never keepDays*24h (a
// spring-forward day is 23 hours and a fall-back day is 25, so the cutoff
// would drift an hour off midnight). In a zone whose DST jump happens AT
// midnight, local midnight does not exist on that day; time.Date then
// normalizes to the first instant that does (e.g. 01:00), which is still the
// start of that local day.
//
// UTC DIGEST DAYS. The Pebble activity store buckets digests by UTC day. A local
// midnight is mid-UTC-day in most zones, so the boundary UTC day is compacted
// in two parts on consecutive nights; CompactByDay clamps each pass at the
// cutoff and merges the second pass into the existing digest. Do not "fix"
// this back to UTC midnight: that would compact part of today in zones east of
// UTC, or keep hours of yesterday in zones west of it.
func nightlyCompactionCutoff(now time.Time, keepDays int) (time.Time, error) {
	if keepDays < 0 || keepDays > MaxCompactDays {
		return time.Time{}, fmt.Errorf("nightly-compact-activity-log: activity_log_full_detail_days must be between 0 and %d, got %d",
			MaxCompactDays, keepDays)
	}
	y, m, d := now.Date()
	startOfToday := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	return startOfToday.AddDate(0, 0, -keepDays), nil
}
