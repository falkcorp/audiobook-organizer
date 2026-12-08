// file: internal/books/backup_flip.go
// version: 1.0.0
// guid: 28d23db5-bde6-47c0-bb6d-8dae20c4beb9
// last-edited: 2026-12-08

package books

import (
	"context"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	corebackup "github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// ABO's backup flip (F8-04a): core backup owns the archives, the restore
// staging and the backup routes (/api/core/v1/backups*), and HEAD's gin
// /api/v1/backup/* routes and books' own restore stager are gone. Like the
// tasks flip it is one predicate, on for good: app.Options.BackupBoot and the
// organizer's pre-organize backup (module.Deps.Backup) both follow it.

// backupFlipOn reports whether this build runs ABO's backups on core: always,
// since F8-04a.
func backupFlipOn() bool { return true }

// annRestoreReason is the divergence reason a staged restore gives the HNSW
// vector store.
const annRestoreReason = "a backup restore is staged, and the next boot swaps in database files the write gate does not see"

// restoreBeforeStage is books' step before core backup writes a restore's
// intent (app.Options.BackupBeforeStage): it runs after the swapper's own
// refusals, so a refused restore runs neither half. First the live HNSW
// store is marked diverged (diverged, the server's MarkHNSWSnapshotDiverged),
// so this run's stop (the restart that applies the restore) writes no
// clean-stop marker for the rows the swap replaces; then the marker on disk
// beside dbPath goes (the offline commands' R1BeforeSwap), so the boot after
// the swap reconciles the vector graph. In that order, so no stop between the
// two can write the marker again. A failed discard fails the stage: a restore
// whose marker survived would boot the old graph over the restored rows.
func restoreBeforeStage(dbPath string, diverged func()) corebackup.BeforeStageFunc {
	return func(context.Context, restorejournal.Intent) error {
		if diverged != nil {
			diverged()
		}
		return database.DiscardHNSWCleanStop(dbPath)
	}
}

// beforeRestoreStage is restoreBeforeStage over this module's store path and
// server, both resolved when a restore is staged (the server exists only
// after Register).
func (m *booksModule) beforeRestoreStage(ctx context.Context, in restorejournal.Intent) error {
	return restoreBeforeStage(m.dbPath, func() {
		if srv := m.srv.Load(); srv != nil {
			srv.MarkHNSWSnapshotDiverged(annRestoreReason)
		}
	})(ctx, in)
}
