// file: internal/plugins/maintenance/app_dir_guard_test.go
// guid: 7c94e0a6-5d31-4b82-9e08-3f61b7d425ac

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/stretchr/testify/require"
)

// rootDirDeps overrides fakeDeps' hard-coded "/lib" with a real temp root.
type rootDirDeps struct {
	fakeDeps
	root string
}

func (d rootDirDeps) RootDir() string { return d.root }

// withPluginAppDirs declares `<root>/backups` and `<root>/openlibrary-dumps` as
// application-owned in the process config, which is where appdirs.Current()
// reads from, and restores the previous values afterwards.
//
// NON-DOT names are essential: a dot-named fixture is already skipped by
// pathutil's pre-existing dot rule, so the test would pass with the AppDirs
// guard deleted. root is used verbatim (never EvalSymlinks'd) so that
// filepath.Rel inside AppDirs compares like with like on macOS.
func withPluginAppDirs(t *testing.T, root string, enabled bool) {
	t.Helper()
	prevBackup, prevDump := config.Get().BackupDir, config.Get().OpenLibraryDumpDir
	prevDB, prevPlaylist := config.Get().DatabasePath, config.Get().PlaylistDir
	if enabled {
		cowV1 := filepath.Join(root, "backups")
		config.SetForTest(func(c *config.Config) { c.BackupDir = cowV1 })
		cowV2 := filepath.Join(root, "openlibrary-dumps")
		config.SetForTest(func(c *config.Config) { c.OpenLibraryDumpDir = cowV2 })
		got := appdirs.Current()
		require.Equal(t, cowV1, got.BackupDir, "the backup dir the walkers will read")
		require.Equal(t, cowV2, got.OpenLibraryDumpDir, "the dump dir the walkers will read")
	} else {
		// Zero EVERY field appdirs.FromConfig reads, not just these two.
		// backup.ResolveDir SYNTHESIZES "backups" when BackupDir is unset and
		// anchors it to the database's own directory, so clearing BackupDir alone
		// still produces a live absolute exclusion whenever DatabasePath is set --
		// and sibling tests in this tree do set it. The assertion below is the real
		// guarantee: it fails loudly if FromConfig ever grows a source field that
		// nobody zeroed here, instead of letting this subtest quietly stop testing
		// the empty case while still passing.
		config.SetForTest(func(c *config.Config) {
			c.BackupDir, c.OpenLibraryDumpDir = "", ""
			c.DatabasePath, c.PlaylistDir = "", ""
		})
		if got := appdirs.Current(); got != (pathutil.AppDirs{}) {
			t.Fatalf("the empty-AppDirs case is not actually empty: %+v", got)
		}
	}
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.BackupDir, c.OpenLibraryDumpDir = prevBackup, prevDump
			c.DatabasePath, c.PlaylistDir = prevDB, prevPlaylist
		})
	})
	requireAppDirsStable(t)
}

// requireAppDirsStable records what the walkers will read from appdirs.Current()
// and fails the test if it reads differently when the test ends. These guard
// tests have failed once under heavy load with app-dir files walked, cause
// unknown; this separates "something else rewrote the global config during the
// test" from "the walk itself was wrong". Call it after registering the config
// restore: cleanups run last-in first-out, so the check sees the test's values.
func requireAppDirsStable(t *testing.T) {
	t.Helper()
	want := appdirs.Current()
	t.Cleanup(func() {
		if got := appdirs.Current(); got != want {
			t.Errorf("global config changed during an app-dir guard test: appdirs.Current() = %+v, was %+v", got, want)
		}
	})
}

// TestRunCleanupOldBackups_SkipsAppDirs pins the app-dir guard on
// maintenance.cleanup-old-backups' call into sweep.RemoveOldBackupFiles. The op
// deletes only names fileops.BackupNameTime accepts (<file>.bak-<unix>[-N] and
// the legacy .bak-YYYYMMDD-HHMMSS) past the retention window, and never enters
// the application's backup or OpenLibrary dump directories. The helper has its
// own copy of the guard cases (internal/sweep/backup_cleanup_test.go); this one
// proves the op passes appdirs.Current() through. scheduler.cleanup-old-backups
// was merged into this op, and its app-dir guard test is this test.
func TestRunCleanupOldBackups_SkipsAppDirs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		appDirs     bool
		wantAppGone bool
	}{
		{"app dirs configured: files inside them survive", true, false},
		{"empty AppDirs: unchanged pre-existing behaviour", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			withPluginAppDirs(t, root, tc.appDirs)

			old := time.Now().Add(-90 * 24 * time.Hour)
			stamp := bakSuffix(90)
			libraryFile := filepath.Join(root, "Author", "Book", "cover.jpg"+stamp)
			backupFile := filepath.Join(root, "backups", "db"+stamp)
			dumpFile := filepath.Join(root, "openlibrary-dumps", "db", "ol"+stamp)
			for _, p := range []string{libraryFile, backupFile, dumpFile} {
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
				require.NoError(t, os.Chtimes(p, old, old))
			}

			p := New(rootDirDeps{root: root})
			require.NoError(t, p.runCleanupOldBackups(context.Background(), nil, &fakeReporter{}))

			require.NoFileExists(t, libraryFile, "a stale library .bak- file must still be removed")
			for _, f := range []string{backupFile, dumpFile} {
				if tc.wantAppGone {
					require.NoFileExists(t, f, "with no app dirs configured, behaviour is unchanged")
				} else {
					require.FileExists(t, f, "DATA LOSS: a file inside an app dir was deleted")
				}
			}
		})
	}
}

// TestFileProvenanceCapture_SkipsAppDirs pins the provenance sweep, whose harm
// is HASHING: pointed at the library root it would read multi-GB backup
// archives end to end.
//
// Roots are operator-supplied, but that does not make what is found BELOW one
// operator-supplied — the guard applies to app dirs discovered inside the tree,
// while ShouldSkipDir's root exemption keeps a root that IS an app dir fully
// walked. Dry run (apply=false) is used so the assertion is on what was WALKED
// without paying for real hashing.
func TestFileProvenanceCapture_SkipsAppDirs(t *testing.T) {
	files := map[string]string{
		filepath.Join("Author", "Book", "library.m4b"):   "a",
		filepath.Join("backups", "archived.m4b"):         "b",
		filepath.Join("openlibrary-dumps", "dumped.m4b"): "c",
	}

	t.Run("app dirs configured: their audio is not walked", func(t *testing.T) {
		p, _, root := newCaptureFixture(t, files)
		withPluginAppDirs(t, root, true)
		res := runCapture(t, p, map[string]any{"roots": []string{root}})
		require.Equal(t, 1, res.Walked, "only the real library file should be walked")
	})

	t.Run("empty AppDirs: whole tree walked, exactly as before", func(t *testing.T) {
		p, _, root := newCaptureFixture(t, files)
		withPluginAppDirs(t, root, false)
		res := runCapture(t, p, map[string]any{"roots": []string{root}})
		require.Equal(t, 3, res.Walked, "with nothing configured behaviour is unchanged")
	})

	t.Run("an app dir named AS the root is still walked in full", func(t *testing.T) {
		p, _, root := newCaptureFixture(t, files)
		withPluginAppDirs(t, root, true)
		dumps := filepath.Join(root, "openlibrary-dumps")
		raw, err := json.Marshal(map[string]any{"roots": []string{dumps}})
		require.NoError(t, err)
		res, err := captureFileProvenanceHEAD(p, context.Background(), raw)
		require.NoError(t, err)
		require.Equal(t, 1, res.Walked,
			"an explicitly named root is a deliberate choice and must not be skipped")
	})
}
