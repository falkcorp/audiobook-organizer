// file: internal/plugins/maintenance/compact_activity_log_head_test.go
// guid: ac5d8d39-f14b-41ca-a69f-f16247833a4d

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// compactActivityLogDef is HEAD's definition; its rationale is on compactActivityLogKind.
func (p *Plugin) compactActivityLogDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              CompactActivityLogDefID,
		Liveness:        sdk.LivenessManual,
		ProgressTimeout: 20 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Compact activity log",
		Description:     "Collapses activity entries older than the chosen cutoff into daily digests.",
		// ResumeRequeue: each chunk folds and deletes its entries in one batch, so a re-run
		// continues from the data (its cutoff moves later by the restart gap).
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-activity-log",
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runCompactActivityLog,
	}
}

// headCompactRecordEnv is the HEAD shells' env: the reporter and p.deps.
type headCompactRecordEnv struct {
	p        *Plugin
	reporter sdk.Reporter
}

func (e headCompactRecordEnv) Log(level slog.Level, msg string, attrs ...slog.Attr) {
	_ = e.reporter.Log(level, msg, attrs...)
}

func (e headCompactRecordEnv) Progress(done, total int, msg string) {
	_ = e.reporter.UpdateProgress(done, total, msg)
}

func (e headCompactRecordEnv) CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error) {
	return e.p.deps.CompactActivityEntries(ctx, cutoff, progress)
}

// runCompactActivityLog is the v2 shell of maintenance.compact-activity-log.
func (p *Plugin) runCompactActivityLog(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	cutoff, startMsg, err := compactActivityLogPlan(raw, time.Now())
	if err != nil {
		return err
	}
	return p.compactAndRecord(ctx, cutoff, startMsg, "compact-activity-log", reporter)
}

// compactAndRecord is the reporting half shared by the manual
// compact-activity-log op and the nightly nightly-compact-activity-log op:
// one call to CompactActivityEntries (the single compaction implementation),
// with per-chunk progress forwarded to the watchdog and a persisted
// CompactActivityLogResult. The two ops differ only in how they compute
// cutoff; everything after that is this function, so a fix to the liveness or
// result shape cannot land on one and miss the other.
func (p *Plugin) compactAndRecord(ctx context.Context, cutoff time.Time, startMsg, opName string, reporter sdk.Reporter) error {
	result, err := compactAndRecordCore(ctx, cutoff, startMsg, headCompactRecordEnv{p: p, reporter: reporter})
	if setErr := opsregistry.ReporterSetResult(reporter, result); setErr != nil {
		if err != nil {
			return fmt.Errorf("%s: %w (and persisting the result failed: %v)", opName, err, setErr)
		}
		return fmt.Errorf("%s: persist result: %w", opName, setErr)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", opName, err)
	}
	return nil
}
