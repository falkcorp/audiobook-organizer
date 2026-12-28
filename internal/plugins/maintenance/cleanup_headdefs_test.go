// file: internal/plugins/maintenance/cleanup_headdefs_test.go
// guid: 5c9d3fb0-29f5-45a3-84bc-5bc27b310c08

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// purgeDeletedDef is HEAD's definition; its rationale is on purgeDeletedKind.
func (p *Plugin) purgeDeletedDef() sdk.OperationDef {
	sched := "0 3 * * *" // 03:00 daily
	return sdk.OperationDef{
		ID:          "maintenance.purge-deleted",
		FormerIDs:   []string{"scheduler.purge-deleted"},
		Permissions: []auth.Permission{auth.PermSettingsManage},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Purge soft-deleted books past retention",
		Description: "Permanently removes soft-deleted books that have exceeded the retention period.",
		// ResumeRequeue: each book's carry and delete happen in one merge-lock hold and a
		// file removal is journaled with the row delete, so a re-run picks up what is left.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.purge-deleted",
		Cancellable:     false,
		Timeout:         2 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesWrite},
		Run:             p.runPurgeDeleted,
	}
}

// runPurgeDeleted is the v2 shell of maintenance.purge-deleted.
func (p *Plugin) runPurgeDeleted(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := runPurgeDeletedCore(ctx, purgeDeletedEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// tombstoneCleanupDef is HEAD's definition; its rationale is on tombstoneCleanupKind.
func (p *Plugin) tombstoneCleanupDef() sdk.OperationDef {
	sched := "0 4 * * *" // 04:00 daily
	return sdk.OperationDef{
		ID:          "maintenance.tombstone-cleanup",
		FormerIDs:   []string{"scheduler.tombstone-cleanup"},
		Permissions: []auth.Permission{auth.PermSettingsManage},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Resolve author tombstone chains",
		Description: "Flattens multi-hop author tombstone chains (A→B→C becomes A→C).",
		// ResumeRequeue: flattening tombstone chains is idempotent.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.tombstone-cleanup",
		Cancellable:     false,
		Timeout:         1 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runTombstoneCleanup,
	}
}

// runTombstoneCleanup is the v2 shell of maintenance.tombstone-cleanup. An
// uninitialised database is HEAD's own precondition, checked before the run
// says anything.
func (p *Plugin) runTombstoneCleanup(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	_, err := runTombstoneCleanupCore(ctx, tombstoneCleanupEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// tempFileCleanupDef is HEAD's definition; its rationale is on tempFileCleanupKind.
func (p *Plugin) tempFileCleanupDef() sdk.OperationDef {
	sched := "30 1 * * *" // 01:30 daily
	return sdk.OperationDef{
		ID:              "maintenance.temp-file-cleanup",
		FormerIDs:       []string{"scheduler.temp-file-cleanup"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: tempFileCleanupProgressTimeout, // LivenessNone requires an explicit budget
		Plugin:          "maintenance",
		DisplayName:     "Clean orphaned temp files",
		Description:     "Removes orphaned *.tmp.m4b / *.tmp.m4a files left by crashed ffmpeg operations.",
		// ResumeRequeue: deleting orphaned temp files is idempotent.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.temp-file-cleanup",
		Cancellable:     false,
		Timeout:         1 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite},
		Run:             p.runTempFileCleanup,
	}
}

// runTempFileCleanup is the v2 shell of maintenance.temp-file-cleanup.
func (p *Plugin) runTempFileCleanup(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := runTempFileCleanupCore(ctx, tempFileCleanupEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// transcodeTempCleanupDef is HEAD's definition; its rationale is on transcodeTempCleanupKind.
func (p *Plugin) transcodeTempCleanupDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.transcode-temp-cleanup",
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		Permissions:     []auth.Permission{auth.PermSettingsManage}, // deletes files
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: tempFileCleanupProgressTimeout, // LivenessNone requires an explicit budget
		Plugin:          "maintenance",
		DisplayName:     "Clean stale transcode temp files",
		Description:     "Removes transcode temp files older than 2 hours under every import path. Previews (counts only) unless dry_run is false.",
		// ResumeRequeue: an age-guarded delete of temp files is idempotent.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.temp-file-cleanup",
		Cancellable:     false,
		Timeout:         1 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite},
		Run:             p.runTranscodeTempCleanup,
	}
}

// runTranscodeTempCleanup reads the import paths on every run, so one added
// after boot is swept without a restart (the boot-time tickers this replaced
// never saw it). Each import path is its own walk root and this DELETES, so
// appdirs.Current() is passed exactly as the tickers did: an app directory
// configured inside an import path is skipped. A path that is gone is logged
// and skipped, not fatal. Without dry_run=false it only counts (preview).
func (p *Plugin) runTranscodeTempCleanup(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	// Owner rule 2026-09-25: an omitted mode is a PREVIEW. The hourly scheduler
	// task passes dry_run=false explicitly.
	dryRun, err := headparams.ParseDryRun("maintenance.transcode-temp-cleanup", raw)
	if err != nil {
		return err
	}
	_, err = runTranscodeTempCleanupCore(ctx, transcodeTempCleanupEnv{p.t6g3HeadBase(ctx, reporter, !dryRun)})
	return err
}

func (p *Plugin) cleanupActivityLogDef() sdk.OperationDef {
	sched := "0 0 * * *" // midnight daily
	return sdk.OperationDef{
		ID:       "maintenance.cleanup-activity-log",
		Liveness: sdk.LivenessManual,
		// Raised from the 5m default on 2026-09-10, when every pass ran on
		// both the Pebble and the SQLite activity backend and a first-night
		// SQLite prune over a never-pruned history was the longest silence
		// this op could have. Compaction, Summarize and Prune now all stamp
		// per chunk/group/batch on the one Pebble store; the value is kept,
		// the same as compact-activity-log, rather than tightened without a
		// measurement.
		ProgressTimeout: 20 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Clean activity log",
		Description:     "Compacts old change entries into daily digests, prunes old debug entries, and removes orphaned activity index entries.",
		// ResumeRequeue: compaction commits each chunk exactly once and prune/repair are
		// idempotent; the worst a re-run can do is write one extra summary row.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-activity-log",
		Cancellable:     false,
		Timeout:         30 * time.Minute,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runCleanupActivityLog,
	}
}

// runCleanupActivityLog is the v2 shell of maintenance.cleanup-activity-log.
func (p *Plugin) runCleanupActivityLog(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := runCleanupActivityLogCore(ctx, cleanupActivityLogEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// cleanupOldBackupsDef is HEAD's definition; its rationale is on cleanupOldBackupsKind.
func (p *Plugin) cleanupOldBackupsDef() sdk.OperationDef {
	sched := "0 5 * * *" // 05:00 daily
	return sdk.OperationDef{
		ID:              "maintenance.cleanup-old-backups",
		FormerIDs:       []string{"scheduler.cleanup-old-backups"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 1 * time.Hour, // LivenessNone requires an explicit budget
		Plugin:          "maintenance",
		DisplayName:     "Clean old backup files",
		Description:     "Removes .bak-* backup files past the configured retention period.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-old-backups",
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite},
		Run:             p.runCleanupOldBackups,
	}
}

// runCleanupOldBackups is the v2 shell of maintenance.cleanup-old-backups.
func (p *Plugin) runCleanupOldBackups(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := runCleanupOldBackupsCore(ctx, cleanupOldBackupsEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// trashCleanupDef is HEAD's definition; its rationale is on trashCleanupKind.
func (p *Plugin) trashCleanupDef() sdk.OperationDef {
	sched := "0 6 * * *" // 06:00 daily
	return sdk.OperationDef{
		ID:              "maintenance.trash-cleanup",
		FormerIDs:       []string{"scheduler.trash-cleanup"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 1 * time.Hour, // LivenessNone requires an explicit budget
		Plugin:          "maintenance",
		DisplayName:     "Purge trashed book versions",
		Description:     "Purges trashed book file versions past their 14-day TTL, then sweeps the files those purges left in place because another row or book named them (report-only until kept_sweep_apply_enabled is on; a file it cannot settle for 3 nights in a row moves its version to purge_failed).",
		// ResumeRequeue: purge states (purging/purge_failed) make a re-run finish a
		// cut-off purge, and the night counter grows at most once per calendar day.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.trash-cleanup",
		Cancellable:     false,
		Timeout:         1 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesWrite},
		Run:             p.runTrashCleanup,
	}
}

// runTrashCleanup is the v2 shell of maintenance.trash-cleanup. It hands the
// core the write that stores the payload on the run's row, which the core makes
// where HEAD did: a result the page cannot read back would leave a run that
// purged versions looking like a run that did nothing, so a failed write is
// reported on the op, joined with the purge's own error.
func (p *Plugin) runTrashCleanup(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := runTrashCleanupCore(ctx, trashCleanupEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, true),
		StoreResult: func(payload TrashCleanupResult) error {
			return opsregistry.ReporterSetResult(reporter, payload)
		},
	})
	return err
}

// ctxOpID extracts the operation ID stored in context by the UOS worker loop.
func ctxOpID(ctx context.Context) string {
	return OpIDFromContext(ctx)
}
