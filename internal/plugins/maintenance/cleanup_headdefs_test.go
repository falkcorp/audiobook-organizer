// file: internal/plugins/maintenance/cleanup_headdefs_test.go
// guid: 5c9d3fb0-29f5-45a3-84bc-5bc27b310c08

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// runPurgeDeleted is the v2 shell of maintenance.purge-deleted.
func (p *Plugin) runPurgeDeleted(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := runPurgeDeletedCore(ctx, purgeDeletedEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// tombstoneCleanupDef is HEAD's definition; its rationale is on tombstoneCleanupKind.
func (p *Plugin) tombstoneCleanupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.tombstone-cleanup",
		Timeout: 1 * time.Hour,
		Run:     p.runTombstoneCleanup,
	}
}

// runTombstoneCleanup is the v2 shell of maintenance.tombstone-cleanup. An
// uninitialised database is HEAD's own precondition, checked before the run
// says anything.
func (p *Plugin) runTombstoneCleanup(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	_, err := runTombstoneCleanupCore(ctx, tombstoneCleanupEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// tempFileCleanupDef is HEAD's definition; its rationale is on tempFileCleanupKind.
func (p *Plugin) tempFileCleanupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.temp-file-cleanup",
		Timeout: 1 * time.Hour,
		Run:     p.runTempFileCleanup,
	}
}

// runTempFileCleanup is the v2 shell of maintenance.temp-file-cleanup.
func (p *Plugin) runTempFileCleanup(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := runTempFileCleanupCore(ctx, tempFileCleanupEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// transcodeTempCleanupDef is HEAD's definition; its rationale is on transcodeTempCleanupKind.
func (p *Plugin) transcodeTempCleanupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.transcode-temp-cleanup",
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 1 * time.Hour,
		Run:     p.runTranscodeTempCleanup,
	}
}

// runTranscodeTempCleanup reads the import paths on every run, so one added
// after boot is swept without a restart (the boot-time tickers this replaced
// never saw it). Each import path is its own walk root and this DELETES, so
// appdirs.Current() is passed exactly as the tickers did: an app directory
// configured inside an import path is skipped. A path that is gone is logged
// and skipped, not fatal. Without dry_run=false it only counts (preview).
func (p *Plugin) runTranscodeTempCleanup(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	// Owner rule 2026-09-25: an omitted mode is a PREVIEW. The hourly scheduler
	// task passes dry_run=false explicitly.
	dryRun, err := headparams.ParseDryRun("maintenance.transcode-temp-cleanup", raw)
	if err != nil {
		return err
	}
	_, err = runTranscodeTempCleanupCore(ctx, transcodeTempCleanupEnv{p.t6g3HeadBase(ctx, reporter, !dryRun)})
	return err
}

// runCleanupActivityLog is the v2 shell of maintenance.cleanup-activity-log.
func (p *Plugin) runCleanupActivityLog(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := runCleanupActivityLogCore(ctx, cleanupActivityLogEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// cleanupOldBackupsDef is HEAD's definition; its rationale is on cleanupOldBackupsKind.
func (p *Plugin) cleanupOldBackupsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.cleanup-old-backups",
		Timeout: 1 * time.Hour,
		Run:     p.runCleanupOldBackups,
	}
}

// runCleanupOldBackups is the v2 shell of maintenance.cleanup-old-backups.
func (p *Plugin) runCleanupOldBackups(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := runCleanupOldBackupsCore(ctx, cleanupOldBackupsEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}

// runTrashCleanup is the v2 shell of maintenance.trash-cleanup. It hands the
// core the write that stores the payload on the run's row, which the core makes
// where HEAD did: a result the page cannot read back would leave a run that
// purged versions looking like a run that did nothing, so a failed write is
// reported on the op, joined with the purge's own error.
func (p *Plugin) runTrashCleanup(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := runTrashCleanupCore(ctx, trashCleanupEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, true),
		StoreResult: func(payload TrashCleanupResult) error {
			return headops.ReporterSetResult(reporter, payload)
		},
	})
	return err
}

type opIDKey struct{}

// WithOpID gives a run shell's context the operation ID its changes go under,
// as a native shell passes rc.RunID().
func WithOpID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, opIDKey{}, id)
}

// ctxOpID is the ID WithOpID stored, or "".
func ctxOpID(ctx context.Context) string {
	id, _ := ctx.Value(opIDKey{}).(string)
	return id
}
