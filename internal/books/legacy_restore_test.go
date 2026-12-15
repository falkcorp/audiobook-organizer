// file: internal/books/legacy_restore_test.go
// guid: 5d0b8a63-1e47-4c92-b7f5-3a6c9e2d8f14

package books

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	corebackup "github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// The staging half of TestLegacyArchiveRestoreThenMigrate (05-backup §5B.9;
// F8-01 invariant I6; F8-04 owns the test and extends it to the migrated
// store and the corpus' per-family counts).

// legacyMarkers is the journal boundary. StageRestore reads it for the live
// store's journal head, which the intent carries as OutgoingSeq into the
// staged record (05-backup §5B.3.4 step 8), so Read answers a fixed head the
// test then finds on the intent. Only Create advances it, and this test lists
// and stages archives and never creates one, so Advance is a test failure, not
// a quiet zero.
type legacyMarkers struct{}

// legacyJournalHead is the live journal head legacyMarkers reports.
const legacyJournalHead = 41

var errMarkersUnused = errors.New("legacy restore test: Create was reached, which this test does not exercise")

func (legacyMarkers) Read(context.Context) (corebackup.Boundaries, error) {
	return corebackup.Boundaries{JournalSeq: legacyJournalHead}, nil
}

func (legacyMarkers) Advance(context.Context) (journal.ServedBoot, error) {
	return journal.ServedBoot{}, errMarkersUnused
}

// legacySettings is the Service's settings with a one-byte free-space margin: the
// default keeps 2 GiB beyond the archive's bytes free before staging, which is a
// property of the machine running the test and not of the restore under test.
func legacySettings() corebackup.Settings {
	s := corebackup.DefaultSettings()
	s.SpaceMargin = 1
	return s
}

// legacyKeys is a keyring that holds nothing: a legacy archive carries no
// provenance and no secret records for core's keyring to cover.
type legacyKeys struct{}

func (legacyKeys) ActiveDeriveID() string { return "d1" }
func (legacyKeys) DeriveKeyFor(string, string) ([]byte, error) {
	return []byte("0123456789abcdef0123456789abcdef"), nil
}
func (legacyKeys) KeyIDs() []string { return nil }
func (legacyKeys) KeyIDsReferenced(context.Context, storage.Reader) ([]string, error) {
	return nil, nil
}

// slotStager creates the intent in the one swap slot, as the kernel's swapper
// does for the staged restore (restorejournal.CreateIntent is its write), and
// keeps the last intent it staged in staged, for the test to read back.
type slotStager struct {
	stateDir string
	staged   *restorejournal.Intent
}

func (s slotStager) Stage(_ context.Context, in restorejournal.Intent) error {
	*s.staged = in
	return restorejournal.CreateIntent(s.stateDir, in)
}

// archiveName splits a legacy archive's file name into core's catalogue prefix
// and the rest (<yyyymmdd>_<hhmmss>.tar.gz).
var archiveName = regexp.MustCompile(`^(.*_)(\d{8}_\d{6}\.tar(\.gz|\.zst)?)$`)

// restoreOfflineErr runs storage restore-offline over the fixture copy at work
// with core's archive extractor and returns its error.
func restoreOfflineErr(t *testing.T, work string, args ...string) error {
	t.Helper()
	stateDir := r2StoreState(work)
	opts := app.Options{
		AppID:             AppID,
		Version:           telemetry.Version(),
		StateDir:          stateDir,
		Env:               []string{storagePathEnv + "=" + r2StoreDB(work)},
		StorageStateFiles: StateFiles(stateDir, r2StoreDB(work)),
		R1BeforeSwap:      database.DiscardHNSWCleanStop,
		StorageFS:         storage.FS{},
	}
	for _, cmd := range app.OfflineCommands(opts, Module()) {
		if cmd.Name != "storage restore-offline" {
			continue
		}
		var out bytes.Buffer
		err := cmd.Run(t.Context(), args, &out)
		t.Logf("storage restore-offline %v: %s", args, out.String())
		return err
	}
	t.Fatal("app.OfflineCommands has no storage restore-offline")
	return nil
}

// TestRestoreBelowUpgradeFloorRefusedAtStaging (R3-02 I-floor-3; 05-backup
// §5B.3.4 step 4): an archive of a pre-R2 store (HEAD's own archive of the R0
// corpus, a legacy-abo/0 file) is refused by the upgrade floor before anything
// is extracted, whether staged through books' stager or restored offline, and
// the refusal names the release to install first. The live store, a store past
// the floor, is left as it was and the swap slot stays empty.
func TestRestoreBelowUpgradeFloorRefusedAtStaging(t *testing.T) {
	r0 := copyR0Corpus(t)
	info, err := legacybackup.CreateBackup(storeDB(r0), "pebble", legacybackup.BackupConfig{BackupDir: t.TempDir(), MaxBackups: 1})
	require.NoError(t, err)
	archive := info.Path

	refused := func(t *testing.T, err error) {
		t.Helper()
		var floor *storage.ErrUpgradeFloor
		require.ErrorAs(t, err, &floor, "the pre-R2 archive was not refused by the upgrade floor")
		require.Equal(t, "v0.233.0", floor.InstallFirst)
	}
	unchanged := func(t *testing.T, work string, before map[string]string) {
		t.Helper()
		require.Equal(t, before, rawKVs(t, r2StoreDB(work)), "the refused restore changed the live store")
		st, err := restorejournal.ReadSlot(vfs.Default, r2StoreState(work))
		require.NoError(t, err)
		require.False(t, st.Busy(), "the refused restore was staged: %+v", st)
	}

	t.Run("staged through books' stager", func(t *testing.T) {
		work := copyR2Store(t)
		before := rawKVs(t, r2StoreDB(work))
		m := archiveName.FindStringSubmatch(filepath.Base(archive))
		require.NotNil(t, m, "archive name %q", filepath.Base(archive))
		build, err := app.BinaryID(app.Options{Version: telemetry.Version()})
		require.NoError(t, err)
		owners := flipOwners()
		dir := filepath.Dir(archive)
		var in restorejournal.Intent
		svc, err := corebackup.New(corebackup.Options{
			AppID: AppID, AppVersion: telemetry.Version(), CoreVersion: "test", BuildID: build,
			Prefix: m[1], Dir: dir, StateDir: r2StoreState(work), DBPath: r2StoreDB(work),
			Owners: owners, Keyring: legacyKeys{}, Markers: legacyMarkers{},
			Stager:    checkedSlotStager{stateDir: r2StoreState(work), suffixes: legacySidecarSuffixes(), staged: &in},
			Settings:  legacySettings,
			Inspector: &corebackup.StorageInspector{Base: storage.OpenOptions{Owners: owners, Build: build}},
		})
		require.NoError(t, err)
		st := coreRestoreStager{svc: svc, dir: dir, dbPath: r2StoreDB(work), restart: func(string) {}}
		marked := 0
		_, err = st.StageRestore(ownerProof(t.Context()), dir, filepath.Base(archive), true, "user:alfred", func() { marked++ })
		refused(t, err)
		require.Zero(t, marked, "a refused restore marked the HNSW store diverged")
		require.Empty(t, in.ID, "the stager was handed an intent")
		entries, err := os.ReadDir(filepath.Dir(r2StoreDB(work)))
		require.NoError(t, err)
		for _, e := range entries {
			require.NotContains(t, e.Name(), "restore-staging", "the refused restore left an extraction")
		}
		unchanged(t, work, before)
	})

	t.Run("offline", func(t *testing.T) {
		work := copyR2Store(t)
		before := rawKVs(t, r2StoreDB(work))
		err := restoreOfflineErr(t, work, "--archive", archive, "--accept-loss")
		refused(t, err)
		require.Contains(t, err.Error(), "install v0.233.0 first")
		unchanged(t, work, before)
	})
}
