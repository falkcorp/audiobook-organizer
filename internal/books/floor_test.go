// file: internal/books/floor_test.go
// guid: d4e4247e-33ab-4714-b2d4-0bc385107e56

package books

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/storage"
)

// bootStoreAt builds the composition over the store laid out at work (db/
// beside state/, as the fixtures are) and returns app.New's error; a boot that
// succeeds is closed.
func bootStoreAt(t *testing.T, work string) error {
	t.Helper()
	edit, base := r2StoreBootConfig(t, work)
	mod, opts, _ := composedOptions(t, false, r2StoreState(work), edit, nil)
	base(&opts)
	opts.StateDir = r2StoreState(work)
	opts.ProcessDefaults = false
	a, err := app.New(t.Context(), opts, mod)
	if err == nil {
		require.NoError(t, a.Close(t.Context()))
	}
	Release(mod)
	return err
}

// withoutDone deletes the done records of ids from the closed store at path,
// as a store whose cutover stopped before those steps committed holds them.
func withoutDone(t *testing.T, path string, ids ...string) {
	t.Helper()
	db, err := pebble.Open(path, &pebble.Options{FormatMajorVersion: database.PebbleFormatMajorVersion})
	require.NoError(t, err)
	for _, id := range ids {
		require.NoError(t, db.Delete([]byte(r2StoreStepKey(id)), pebble.Sync))
	}
	require.NoError(t, db.Close())
}

// TestPreR2StoreRefusedByR3 (R3-02 I-floor-1; 05-storage §5S.3.5): a store that
// did not finish R2's cutover is refused by books' upgrade floor before
// anything is written: an R1 store (the R0 corpus, which no R2 build booted), an
// R2 store whose tasks cutover (M4) did not commit, and one killed before the
// identity cutover (M3) committed, which closes M3-RETIREMENT-GUARD: with M3
// gone from the manifest, the floor refuses that store before P4d/P5 can seed
// core identity over HEAD's accounts. The refusal names v0.233.0, the process
// would exit 78 with "install v0.233.0 first" as its last line, and every row
// and every file in the store's directory is as it was (the state directory
// gets the boot's log and swap lock, as any boot's does).
func TestPreR2StoreRefusedByR3(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the composition over store fixtures")
	}
	for _, c := range []struct {
		name    string
		store   func(t *testing.T) string
		missing []string
	}{
		{"R1 store", copyR0Corpus, flipshape.CutoverStepIDs},
		{"R2 store whose M4 did not commit", func(t *testing.T) string {
			work := copyR2Store(t)
			withoutDone(t, r2StoreDB(work), flipshape.TasksCutoverID, flipshape.TasksActivityRewriteID)
			return work
		}, []string{flipshape.TasksCutoverID, flipshape.TasksActivityRewriteID}},
		{"R2 store killed before M3 committed", func(t *testing.T) string {
			work := copyR2Store(t)
			withoutDone(t, r2StoreDB(work), flipshape.IdentityCutoverID)
			return work
		}, []string{flipshape.IdentityCutoverID}},
	} {
		t.Run(c.name, func(t *testing.T) {
			work := c.store(t)
			rows, files := rawKVs(t, r2StoreDB(work)), dirImage(t, filepath.Dir(r2StoreDB(work)))

			err := bootStoreAt(t, work)
			floor, ok := errorsAsFloor(err)
			require.Truef(t, ok, "the boot was not refused by the upgrade floor: %v", err)
			require.Equal(t, "v0.233.0", floor.InstallFirst)
			for _, id := range c.missing {
				require.Containsf(t, floor.Missing, storage.StepRef{Owner: flipshape.BooksOwner, DataMigration: id}, "the refusal does not name %s", id)
			}

			var stderr bytes.Buffer
			slept := time.Duration(0)
			code := app.ExitStatus(err, &stderr, func(string) string { return "" }, func(d time.Duration) { slept = d })
			require.Equal(t, 78, code)
			lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
			require.Equal(t, "install v0.233.0 first", lines[len(lines)-1])
			require.Zero(t, slept, "a refusal outside launchd waited")

			require.Equal(t, rows, rawKVs(t, r2StoreDB(work)), "the refused boot changed the store's rows")
			require.Empty(t, imageDiff(files, dirImage(t, filepath.Dir(r2StoreDB(work)))), "the refused boot wrote beside the store")
		})
	}
}

// TestR2StorePassesTheFloor: the store R2 leaves boots past the floor.
func TestR2StorePassesTheFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the composition over the store fixture")
	}
	require.NoError(t, bootStoreAt(t, copyR2Store(t)))
}

// TestFreshInstallPostFloorBootsTwice (R3-02 I-floor-2; IMPL-7): this build
// registers none of M2..M6, and a fresh install's one batch records every step
// the floor requires as done, so the store it creates passes the floor at its
// second boot too.
func TestFreshInstallPostFloorBootsTwice(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the composition twice")
	}
	work := tempDir(t)
	stateDir, dbPath := r2StoreState(work), r2StoreDB(work)
	for boot := 1; boot <= 2; boot++ {
		mod, opts, _ := composedOptions(t, false, stateDir, func(c *config.Config) { c.DatabasePath = dbPath }, nil)
		opts.StorageFS = storage.FS{}
		opts.StateDir = stateDir
		opts.ProcessDefaults = false
		a, err := app.New(t.Context(), opts, mod)
		require.NoErrorf(t, err, "boot %d", boot)
		for _, id := range flipshape.CutoverStepIDs {
			done, err := a.StorageAdmin().DataMigrationDone(t.Context(), id)
			require.NoError(t, err)
			require.Truef(t, done, "boot %d: %s is not recorded done", boot, id)
		}
		require.NoError(t, a.Close(t.Context()))
		Release(mod)
	}
	// The install batch stamps the legacy projection at the raised value, so
	// the store's own rows (all a checkpoint or a backup archive carries)
	// refuse every pre-guard build, and the open-time repair never writes
	// HEAD's absent-stamp value 1 over a store installed past the floor.
	var row database.UserPreference
	require.NoError(t, json.Unmarshal([]byte(rawKVs(t, dbPath)["preference:storage_format"]), &row), "no storage_format stamp row")
	require.NotNil(t, row.Value)
	var dv database.DatabaseVersion
	require.NoError(t, json.Unmarshal([]byte(*row.Value), &dv))
	require.Equal(t, 2, dv.Version, "a fresh install's storage_format stamp")
}

func errorsAsFloor(err error) (*storage.ErrUpgradeFloor, bool) {
	return errors.AsType[*storage.ErrUpgradeFloor](err)
}
