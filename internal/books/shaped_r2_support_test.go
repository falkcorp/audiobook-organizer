// file: internal/books/shaped_r2_support_test.go
// version: 0.1.0
// guid: 5d0b7e94-3a61-4c2f-9e18-b47a60d3c5f2
// last-edited: 2026-11-22

package books

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/storage"
)

// The production-shaped store is the frozen R2 fixture (testdata/r2store, the
// store the R2 release leaves behind) grown to the P1 counts and sizes by
// scripts/r2corpus/shapedr2. It is laid out exactly as the fixture is, db/ beside
// state/, with store_manifest.json and shaped_report.json beside both. This file
// holds what the two shaped-store tests (the boot-time measurement and the scale
// invariants) share, and imports nothing of the cutover: R3-02e-1 deletes the
// cutover steps and the R0 corpus, and these tests stay.

const (
	// shapedBuildDir is the directory the R2 fixture's generator built under: the
	// paths the store holds name it (r2StoreBuildDir, which lives in a regen-tagged
	// file this one cannot name).
	shapedBuildDir = "/tmp/r2store-generator"
	// shapedReportFile is the generator's counts-only report, written beside
	// store_manifest.json; the invariants test reads the scale and the per-family
	// counts the generator claims from it and checks them against the store.
	shapedReportFile = "shaped_report.json"
)

// shapedBootConfig returns the config edit and options that boot the composition
// on a copy of the shaped store at work as serve boots a store R2 left: on disk,
// the copy's own key, the ABS settings the stored settings say, and the
// directories core config names (playlists, the OpenLibrary dumps, which M2
// moved into core config and which name the generator's build directory)
// pointed at the copy through the environment layer, which outranks the store.
// root_dir has no environment name: R2 leaves it in the settings blob, and the
// booted projection reads it from there (shapedRepointRoot points the blob at
// the copy before the first boot), as in production.
func shapedBootConfig(t *testing.T, work string) (func(*config.Config), func(*app.Options)) {
	t.Helper()
	stateDir := r2StoreState(work)
	key, err := os.ReadFile(database.EncryptionKeyPath(stateDir))
	require.NoError(t, err, "the shaped store holds no settings key")
	playlists := filepath.Join(work, "playlists")
	dumps := filepath.Join(work, "library", "openlibrary-dumps")
	t.Setenv("ABO_BOOKS_PLAYLIST_DIR", playlists)
	t.Setenv("ABO_BOOKS_OPENLIBRARY_DUMP_DIR", dumps)
	edit := func(c *config.Config) {
		c.DatabasePath = r2StoreDB(work)
		c.PlaylistDir = playlists
		c.OpenLibraryDumpDir = dumps
		c.ABSAPIEnabled = true
		c.ABSAuthModes = "jwt"
		c.ABSJWTSecret = "synthetic-shaped-store-secret-0123456789abcdef"
	}
	opt := func(o *app.Options) {
		o.StorageFS = storage.FS{}
		// sandboxStateDirAt wrote a fixed key; the store's secrets are sealed
		// under its own.
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(stateDir), key, 0o600))
	}
	return edit, opt
}

// shapedRepointRoot rewrites the settings blob's root_dir, which names the
// generator's build directory, to the copy at work. It is done offline, once,
// before the first boot opens the store: the Engine projects the blob before any
// composed-boot hook runs, so a hook's edit would land after the boot had used
// the generator's root. The opener is the one R2 serves a store with
// (StandaloneOptions), so it admits the level the fixture is at.
func shapedRepointRoot(t *testing.T, work string) {
	t.Helper()
	r2StoreSeed(t, work, func(st *database.PebbleStore) {
		s, err := st.GetSetting("config_blob")
		require.NoError(t, err)
		require.NotNil(t, s, "the shaped store holds no settings blob")
		require.Contains(t, s.Value, shapedBuildDir, "the settings blob does not name the generator's build directory")
		require.NoError(t, st.SetSetting("config_blob", strings.ReplaceAll(s.Value, shapedBuildDir, work), s.Type, false))
	})
}
