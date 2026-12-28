// file: internal/plugins/maintenance/cleanup_head_test.go
// guid: 25f801bd-7712-49e4-ad0d-7610759814a2

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
)

func (p *Plugin) runPurgeOldLogs(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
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
