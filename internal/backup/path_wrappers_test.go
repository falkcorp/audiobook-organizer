// file: internal/backup/path_wrappers_test.go
// version: 1.0.3
// guid: 747b560c-7210-40b1-bfb9-50efcbb78f38
// last-edited: 2026-11-09

package backup

import (
	"context"
)

func extractArchive(archivePath, targetPath string, snapshotDirs []string) error {
	return extractArchiveRecording(archivePath, targetPath, snapshotDirs, nil)
}

func extractStore(ctx context.Context, archivePath, storeDir string) (string, bool, error) {
	x, err := extractStoreRecording(ctx, archivePath, storeDir)
	return x.sum, x.verified, err
}

// extractBackup extracts the archive at backupPath into targetPath, every
// entry confined to it: the archive mechanics the round-trip tests check.
// Production never extracts beside a live store any more; the live restore
// stages through StageRestore and ExtractStore (R1-25).
func extractBackup(backupPath, targetPath string) error {
	return extractArchive(backupPath, targetPath, nil)
}
