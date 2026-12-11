// file: internal/books/offline_state_dir_agree_test.go
// version: 0.1.0
// guid: 8e3b6d14-7c20-4a95-b1f8-5d9a02c47e36
// last-edited: 2026-11-28

package books

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/falkcorp/mediacore/config"
)

// TestOfflineOptions_StateDirIsTheOneServeResolves: storage restore-offline
// records, at apply time, whether the state directory holds
// backup.location.json, and reads it from Options.StateDir. The record is only
// worth anything when that directory is the one serve's boot resolves for the
// same inputs, so the offline options take it from the same resolver
// (ResolveBootPaths), the store path and the state-file table with it. Two
// inputs: nothing named (core's default under the state directory), and a
// store a flag names outside it.
func TestOfflineOptions_StateDirIsTheOneServeResolves(t *testing.T) {
	flagged := filepath.Join(t.TempDir(), "batcave", "main.pebble")
	for _, tc := range []struct {
		name string
		boot BootInputs
	}{
		{"nothing named", BootInputs{}},
		{"a store named by a flag", BootInputs{Flags: map[coreconfig.Path]string{"core.storage.path": flagged}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := composedOptions(t, false, "", nil, nil)
			serve, err := Options(c, ServeInputs{Server: c.serveConfig(), Boot: tc.boot})
			require.NoError(t, err)
			// restore-offline stages a swap beside the store: a writing command,
			// so its resolve is the creating one serve's is (readOnly false).
			off, err := OfflineOptions(tc.boot, false)
			require.NoError(t, err)

			require.NotEmpty(t, serve.StateDir, "serve resolved no state directory; the comparison proves nothing")
			require.Equal(t, serve.StateDir, off.StateDir,
				"the offline commands record the restore's evidence against another state directory than serve boots with")
			require.Equal(t, serve.StorageStateFiles, off.StorageStateFiles,
				"the offline commands copy another state-file table than serve's")
		})
	}
}

// TestOfflineOptions_ArchivesReadThroughCoresExtractor: storage
// restore-offline --archive must read the archives this build writes.
// core.backup.create writes mediacore-backup/1 since F8-04a, and only core's
// backup.ExtractStore (the default when the app sets none) reads that format
// as well as HEAD's legacy-abo/0. HEAD's internal/backup extractor, set here
// until 2026-12-09, read legacy-abo/0 only and refused every archive the
// running build made (F6/F8 prod-copy rehearsal 1: "the archive holds [db
// mediacore-manifest.json] at its top level").
func TestOfflineOptions_ArchivesReadThroughCoresExtractor(t *testing.T) {
	composedOptions(t, false, "", nil, nil)
	off, err := OfflineOptions(BootInputs{}, false)
	require.NoError(t, err)
	require.Nil(t, off.R1ArchiveExtract,
		"an app extractor replaces core's, which is the only one that reads core.backup.create's archives")
}
