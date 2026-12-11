// file: internal/decisions/backup_test.go
// version: 1.0.4
// guid: d6a41f93-58e2-4b07-9c1d-3e8f720b5a64
// last-edited: 2026-11-09

package decisions_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/decisions"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	corebackup "github.com/falkcorp/mediacore/backup"
)

// A decision made today must come back from tomorrow's backup: the backup
// codec is not prefix-filtered, and this pins that with a real on-disk store,
// the production checkpoint path and the live restore's verified extractor.
func TestBackupRoundTrip_DecisionsSurvive(t *testing.T) {
	parent := t.TempDir()
	dbPath := filepath.Join(parent, "audiobooks.pebble")
	kv, err := database.NewPebbleStore(dbPath)
	require.NoError(t, err)

	before := seedDecisions(t, kv)
	require.NotEmpty(t, before)
	s := decisions.New(kv)
	rejected := 0
	require.NoError(t, s.Iterate(t.Context(), decisions.Filter{}, func(r decisions.Record) error {
		if r.Decision == decisions.DecisionReject {
			rejected++
		}
		return nil
	}))
	require.Equal(t, 3, rejected)

	backupDir := filepath.Join(t.TempDir(), "backups")
	info, err := legacybackup.CreateBackupWithCheckpoint(kv, dbPath, "pebble", legacybackup.BackupConfig{BackupDir: backupDir, MaxBackups: 5})
	require.NoError(t, err)
	require.NoError(t, kv.Close())

	// The restore's extractor (core's backup.ExtractStore, which both the
	// staged and the offline restore use): the archive's sidecar is checked,
	// and the store lands in an empty directory.
	restoredDir := filepath.Join(t.TempDir(), "audiobooks.pebble")
	require.NoError(t, os.Mkdir(restoredDir, 0o700))
	id, err := corebackup.ExtractStore(t.Context(), info.Path, restoredDir)
	require.NoError(t, err)
	require.Equal(t, string(corebackup.LegacyArchiveID(filepath.Base(info.Path), info.Checksum)), id)

	restored, err := database.NewPebbleStore(restoredDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = restored.Close() })

	requireIntact(t, restored, before, "backup + restore")

	// And the restored store still enforces the vetoes it was backed up with.
	rs := decisions.New(restored)
	got, err := rs.PairVetoed("book", "b1", "b3", decisions.FamilySameWork)
	require.NoError(t, err)
	require.True(t, got)
	got, err = rs.PairVetoed("book", "big000", "big054", decisions.FamilySameWork)
	require.NoError(t, err)
	require.True(t, got, "membership rows of a large rejected set survive too")
}
