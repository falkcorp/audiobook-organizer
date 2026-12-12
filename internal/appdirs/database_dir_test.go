// file: internal/appdirs/database_dir_test.go
// guid: 1a06f2b8-5d47-4e93-8c20-b7e14a385c96

package appdirs

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// TestFromConfig_ExcludesProductionsRealLayout uses the exact paths production
// ran with after the 2026-09-09 database relocation, because the whole point of
// this change is a deployment that already exists.
//
// Everything the app owns now sits INSIDE the library root. Before this,
// `.appdata` was kept out of library walks purely by its leading dot.
func TestFromConfig_ExcludesProductionsRealLayout(t *testing.T) {
	const root = "/mnt/bigdata/books/audiobook-organizer"
	libroot.SetForTest(t, root)
	cfg := config.Config{
		DatabasePath: root + "/.appdata/audiobooks.pebble",
	}

	app := FromConfig(&cfg)

	if got, want := app.DatabaseDir, root+"/.appdata"; got != want {
		t.Errorf("DatabaseDir = %q, want %q — it must be the DIRECTORY holding the "+
			"database, so the siblings that resolve beside it (certs/, "+
			"library.bleve, .bootstrap-token) are excluded too", got, want)
	}
	// The properties that actually matter, asserted through the real predicate.
	for _, dir := range []string{
		root + "/.appdata",
		root + "/.appdata/certs",
		root + "/.appdata/audiobooks.pebble",
	} {
		if !pathutil.ShouldSkipDir(root, dir, app) {
			t.Errorf("ShouldSkipDir(%q) = false; application state must never be walked", dir)
		}
	}

	// And ordinary library content must still be walked. Without this the test
	// would pass on an AppDirs that excluded everything.
	book := filepath.Join(root, "Brandon Sanderson", "Mistborn")
	if pathutil.ShouldSkipDir(root, book, app) {
		t.Errorf("ShouldSkipDir(%q) = true; that is library content", book)
	}
}

// TestFromConfig_ProtectsADatabasePathWithNoDot is the case the dot rule cannot
// reach, and the one Settings > Paths now makes reachable by typing.
func TestFromConfig_ProtectsADatabasePathWithNoDot(t *testing.T) {
	const root = "/mnt/bigdata/books/audiobook-organizer"
	libroot.SetForTest(t, root)
	cfg := config.Config{
		DatabasePath: root + "/appdata/audiobooks.pebble", // no dot
	}

	app := FromConfig(&cfg)
	dbDir := root + "/appdata"

	if pathutil.ShouldSkipDir(root, dbDir, pathutil.AppDirs{}) {
		t.Fatal("control broken: a non-dot directory is skipped with an empty AppDirs")
	}
	if !pathutil.ShouldSkipDir(root, dbDir, app) {
		t.Errorf("ShouldSkipDir(%q) = false; a live Pebble store inside the library "+
			"tree would be scanned as content", dbDir)
	}
}

// TestFromConfig_RelativeDatabasePathExcludesNothing pins the default install.
// database_path defaults to the relative "audiobooks.pebble"; cleanAbs drops it,
// and it must not turn into a "." prefix that matches the whole library.
func TestFromConfig_RelativeDatabasePathExcludesNothing(t *testing.T) {
	const root = "/srv/books"
	libroot.SetForTest(t, root)
	cfg := config.Config{DatabasePath: "audiobooks.pebble"}

	app := FromConfig(&cfg)
	if app.DatabaseDir != "" {
		t.Errorf("DatabaseDir = %q, want \"\" for a relative database_path", app.DatabaseDir)
	}

	book := filepath.Join(root, "Some Author", "Some Title")
	if pathutil.ShouldSkipDir(root, book, app) {
		t.Error("a relative database_path just excluded the entire library")
	}
}

// TestFromConfig_ClearedConfigIsZero is the negative control for the
// `empty AppDirs` guard tests across the codebase, which clear every
// operator-settable path in config.AppConfig and then compare Current()
// against the zero AppDirs.
//
// RootDir cannot be cleared there (it IS the walk root), so a fully cleared
// config must still produce the zero value with RootDir set. Until 01-P75 it
// did not: the activity database's default resolved under RootDir, and a
// ClearedBaseline helper carried that one field. With the SQLite activity
// backend gone the helper went too, and this pins the plain comparison: with
// one source field left set, Current() must differ from the zero value, or the
// guard controls have stopped guarding.
func TestFromConfig_ClearedConfigIsZero(t *testing.T) {
	const root = "/mnt/bigdata/books/audiobook-organizer"
	prev := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prev) })

	libroot.SetForTest(t, root)
	config.ReplaceForTest(config.Config{})
	if got := Current(); got != (pathutil.AppDirs{}) {
		t.Fatalf("a fully cleared config must give the zero AppDirs; got %+v", got)
	}

	// Now leave ONE source field set, exactly as a future careless caller would.
	for name, mutate := range map[string]func(*config.Config){
		"BackupDir":          func(c *config.Config) { c.BackupDir = root + "/backups" },
		"OpenLibraryDumpDir": func(c *config.Config) { c.OpenLibraryDumpDir = root + "/dumps" },
		"PlaylistDir":        func(c *config.Config) { c.PlaylistDir = root + "/playlists" },
		"DatabasePath":       func(c *config.Config) { c.DatabasePath = root + "/.appdata/db.pebble" },
	} {
		t.Run(name, func(t *testing.T) {
			libroot.SetForTest(t, root)
			config.ReplaceForTest(config.Config{})
			config.SetForTest(mutate)
			if got := Current(); got == (pathutil.AppDirs{}) {
				t.Errorf("%s was left set and Current() still returned the zero AppDirs — "+
					"the empty-AppDirs negative controls are no longer guarding anything", name)
			}
		})
	}
}

// TestFromConfig_NilConfigIsSafe — Current() passes &config.AppConfig, which is
// a real struct, but FromConfig is exported and the nil branch already exists.
func TestFromConfig_NilConfigIsSafe(t *testing.T) {
	app := FromConfig(nil)
	if app != (pathutil.AppDirs{}) {
		t.Errorf("FromConfig(nil) must be the zero value, got %+v", app)
	}
}
