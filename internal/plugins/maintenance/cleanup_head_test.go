// file: internal/plugins/maintenance/cleanup_head_test.go
// version: 1.0.0
// guid: 25f801bd-7712-49e4-ad0d-7610759814a2
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) purgeOldLogsDef() sdk.OperationDef {
	sched := "0 2 * * 0" // 02:00 every Sunday
	return sdk.OperationDef{
		ID: "maintenance.purge-old-logs",
		// LivenessManual: runPurgeOldLogs reports after every committed chunk
		// (5,000 rows) AND every 10,000 scanned rows (the store's scan
		// heartbeat), so a run that scans months of unexpired rows with nothing
		// to delete still reports. Before 2026-10-11 the whole backlog went in
		// one commit and the op could not report, so it was LivenessNone with a
		// 30-minute silence budget. The budget stays at 30 minutes: a row-count
		// heartbeat cannot fire while a single iterator step is skipping a long
		// run of point tombstones (what the first purge leaves at the front of
		// the syslog: keyspace until compaction drops them), and that stretch
		// is slow but not stuck.
		Liveness:        sdk.LivenessManual,
		ProgressTimeout: 30 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Prune old logs",
		Description:     "Prunes system log entries and legacy operation log rows older than the configured retention period (log_retention_days). Never touches undo history.",
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.purge-old-logs",
		// Cancellable: the prune checks ctx between chunks and every 10,000
		// scanned rows, so a cancel (or the
		// Timeout below) stops it with every committed chunk kept and the rest
		// left for the next run. It was false while one batch could not be
		// interrupted.
		Cancellable:  true,
		Isolate:      false,
		Timeout:      30 * time.Minute,
		Schedule:     &sched,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runPurgeOldLogs,
	}
}

func (p *Plugin) runPurgeOldLogs(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	retentionDays := p.deps.LogRetentionDays()
	if retentionDays <= 0 {
		_ = reporter.Log(slog.LevelInfo, "Log purge disabled (log_retention_days is -1, keep forever), skipping")
		return nil
	}
	_ = reporter.UpdateProgress(0, 0, fmt.Sprintf("Pruning logs older than %d days", retentionDays))
	total, err := p.deps.PruneOldLogs(ctx, retentionDays, func(kind string, scanned, totalPruned int) {
		// Called per committed chunk and per scan heartbeat; either way it
		// stamps the watchdog's liveness clock.
		_ = reporter.UpdateProgress(totalPruned, 0, fmt.Sprintf(
			"Pruned %d records so far; scanning %s (%d rows checked)", totalPruned, kind, scanned))
	})
	if err != nil {
		// Chunks committed before the failure or cancel stay deleted; say how
		// many, then return the error unchanged so the run is recorded as
		// failed or canceled rather than as a clean prune.
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("Log purge stopped after pruning %d records: %v", total, err))
		return err
	}
	_ = reporter.Log(slog.LevelInfo, fmt.Sprintf("Pruned %d records older than %d days", total, retentionDays))
	return nil
}
