// file: internal/books/crash_matrix_test.go
// guid: 1a6f3d82-9c4e-4b17-8e25-7d0b5c9a2f61

package books

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/coretest/crashmatrix"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// TestBootCrashMatrix_ABO is ABO's instance of the boot crash matrix
// (05-storage §5S.3.16, §5S.10; 06 §6.5.1; 09 §9.4 R1): R1-21's kit over
// books' storage boot, broken at every durable write, rename and fsync from
// P0a to readiness, by a kill and by an error return, then rebooted to
// readiness with the kit's invariants checked. The scenarios are the
// starting states an install past the R3 upgrade floor boots from (see
// aboCrashFixtures): a fresh install, the store R2 leaves (with the next
// books step to run), its checkpoint and keyring leftovers, and R1-25's
// swaps, a booted store with an archive restore staged by books' live
// restore stager (under this build's ID, so the boot swaps it in, and under
// another build's, so the boot rejects it) and one with `storage reset
// --kind store` staged (the boot sets the store aside and installs fresh).
//
// What books writes before readiness is its storage declaration's: the
// claims' bookkeeping, the versioned steps, the version
// rows and the projection, all through core storage under the kit's labels
// (storage.step.batch and the rest). Books' Register commits no write
// (TestBooksConstructorWritesNothing), so the module booted here is books'
// manifest without its Register: the server it builds reads process-wide
// state (the global store, AppConfig) that the kit's concurrent boots would
// share. Books' start hooks (the settings load's writes, the boot repairs)
// run after Run's start step (1) under no writer-table label yet, and the
// R0-written fixture corpus is F2-12's; both join this matrix when core
// labels module start hooks and the corpus lands (todo.d
// 2026-11-08-crash-matrix-abo-start-hooks.md).
func TestBootCrashMatrix_ABO(t *testing.T) {
	if testing.Short() {
		t.Skip("the boot crash matrix: extraction-gates runs it")
	}
	for _, f := range aboCrashFixtures(t) {
		t.Run(f.Name, func(t *testing.T) {
			t.Parallel()
			crashmatrix.Run(t, crashmatrix.Scenario{Build: aboStorageBuild(f), Fixtures: []crashmatrix.Fixture{f}})
		})
	}
}

// TestBootCrashMatrix_ABOCoversEveryWriter: every writer-table label books'
// storage boot can reach is reached by a fixture's fault-free boot, so the
// matrix breaks it. The labels no ABO fixture reaches are listed with the
// reason.
func TestBootCrashMatrix_ABOCoversEveryWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("the boot crash matrix: extraction-gates runs it")
	}
	observed := map[string]bool{}
	for _, f := range aboCrashFixtures(t) {
		for l := range crashmatrix.Observed(t, crashmatrix.Scenario{Build: aboStorageBuild(f), Fixtures: []crashmatrix.Fixture{f}}) {
			observed[l] = true
		}
	}
	missing, stale := crashmatrix.Unobserved(crashmatrix.Rows(), observed, aboUnreachedLabels())
	for _, l := range missing {
		t.Errorf("label %s: no ABO fixture's fault-free boot reaches it, so the matrix never breaks that writer", l)
	}
	for _, l := range stale {
		t.Errorf("allowlist entry %s: an ABO fixture reaches it, or no writer-table row lists it; drop it", l)
	}
}

// aboCrashFixtures are the matrix's starting states, each a state directory
// holding an encryption key and a store directory beside it, as an install
// has them: fresh; the store R2 leaves (testdata/r2store), which every R3
// install upgrades from (its boot runs nextBooksStep behind a pre-migration
// checkpoint); that store with a record-less checkpoint directory (P4a's
// sweep), killed before its step's batch (the next boot reuses the open
// checkpoint) and before its checkpoint's completion (the next boot completes
// the stranded attempt); the store a first boot already took through its upgrade,
// beside three things the checkpoint sweeper's first sweep after readiness
// handles (an expired completed checkpoint, another install's open one, a
// record-less directory); the R2 store holding core keys without an install
// marker, which every boot refuses after P2 (the failed boot's storage
// close); the R2 store beside a keyring temporary file a killed keyring write
// left (secrets.keyring.stale); and the swap fixtures (aboRestoreFixture, aboResetStoreFixture): a
// booted store with an archive restore staged under the kit's binary ID and
// under another build's, and one with a store reset staged. A pre-R2 store
// is refused by books' upgrade floor before anything is written
// (TestPreR2StoreRefusedByR3), so it has no crash window to break.
func aboCrashFixtures(t *testing.T) []crashmatrix.Fixture {
	t.Helper()
	mk := func(name string, write func(dbPath string)) crashmatrix.Fixture {
		root := tempDir(t)
		f := crashmatrix.Fixture{Name: name, StateDir: filepath.Join(root, "state"), DBDir: filepath.Join(root, "db", "audiobooks.pebble")}
		require.NoError(t, os.MkdirAll(f.StateDir, 0o700))
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(f.StateDir), make([]byte, 32), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Dir(f.DBDir), 0o700))
		if write != nil {
			write(f.DBDir)
		}
		return f
	}
	// r2 puts the store R2 leaves at p (a store directory named
	// audiobooks.pebble, as the fixture's sidecars are).
	r2 := func(p string) {
		require.NoError(t, copyR2StoreTree(filepath.Join(filepath.FromSlash(r2StoreDirRel), "db"), filepath.Dir(p)))
		// The fixture's state directory beside it: its key file and the keyring
		// its secrets are sealed under, with the modes a serving install has.
		state := filepath.Join(filepath.Dir(filepath.Dir(p)), "state")
		require.NoError(t, os.Remove(database.EncryptionKeyPath(state)))
		require.NoError(t, copyR2StoreTree(r2StoreState(filepath.FromSlash(r2StoreDirRel)), state))
		for _, name := range []string{".encryption_key", "secrets.keyring"} {
			require.NoError(t, os.Chmod(filepath.Join(state, name), 0o600))
		}
	}
	garbage := mk("checkpoint-garbage", r2)
	cp := filepath.Join(filepath.Dir(garbage.DBDir), ".mediacore-checkpoints", "20260101T000000Z-deadbeef", "db")
	require.NoError(t, os.MkdirAll(cp, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cp, "OPTIONS-000001"), []byte("riddler"), 0o600))
	reused := mk("checkpoint-reused", r2)
	reused.Mutate = crashmatrix.KillAt(t, reused, aboStorageBuild(reused), "storage.step.batch", 0)
	stranded := mk("attempt-stranded", r2)
	stranded.Mutate = crashmatrix.KillAt(t, stranded, aboStorageBuild(stranded), "storage.checkpoint.complete", 0)
	foreign := mk("foreign-keys", func(p string) {
		r2(p)
		r2StoreWithForeignKeys(t, p, map[string]string{"c/rogue": "x"})
	})
	foreign.Refusal = storage.ErrForeignKeys
	staleTemp := mk("keyring-stale-temp", func(p string) {
		r2(p)
		state := filepath.Join(filepath.Dir(filepath.Dir(p)), "state")
		require.NoError(t, os.WriteFile(filepath.Join(state, "secrets.keyring.tmp-0123456789ab"), []byte("half a keyring"), 0o600))
	})
	sweep := mk("checkpoints-to-sweep", r2)
	require.NoError(t, crashmatrix.Boot(t, aboStorageBuild(sweep), sweep))
	addCheckpointsToSweep(t, sweep.DBDir)
	return []crashmatrix.Fixture{
		mk("fresh", nil),
		mk("r2-store", r2),
		garbage, reused, stranded, foreign, staleTemp, sweep,
		aboRestoreFixture(t, mk, "restore-archive", crashmatrix.BuildID),
		aboRestoreFixture(t, mk, "restore-other-build", "an-older-abo-build"),
		aboResetStoreFixture(t, mk),
	}
}

// aboRestoreFixture is a booted ABO store with an archive restore staged by
// core's backup Service with books' before-stage step, as POST
// /api/core/v1/backups/{id}/restore stages it since the backup flip (F8-04a;
// R1-25 before it, through HEAD's stager): the archive is HEAD's backup of
// another booted ABO store, and the intent is staged under buildID on the kit's
// clock, with no staged record (the stager writes none; P0a writes it first). Under the
// kit's binary ID the next boot swaps it in (TestInflightBeforeFirstRename's
// ABO case: the matrix kills between every rename of the swap); under
// another binary's it rejects it and the live store stays.
func aboRestoreFixture(t *testing.T, mk func(string, func(string)) crashmatrix.Fixture, name, buildID string) crashmatrix.Fixture {
	t.Helper()
	f := mk(name, nil)
	require.NoError(t, crashmatrix.Boot(t, aboStorageBuild(f), f))
	src := mk(name+"-source", nil)
	require.NoError(t, crashmatrix.Boot(t, aboStorageBuild(src), src))
	backups := filepath.Join(filepath.Dir(src.DBDir), "backups")
	info, err := legacybackup.CreateBackup(src.DBDir, "pebble", legacybackup.BackupConfig{BackupDir: backups, MaxBackups: 5})
	require.NoError(t, err)
	stager := newCoreRestoreStager(t, coreStagerSite{dir: backups, stateDir: f.StateDir, dbPath: f.DBDir, buildID: buildID, clock: crashmatrix.Now},
		nil, func(string) {})
	_, err = stager.StageRestore(ownerProof(context.Background()), backups, info.Filename, true, "user:alfred", nil)
	require.NoError(t, err, "fixture %s: stage", name)
	return f
}

// aboResetStoreFixture is a booted ABO store with `storage reset --kind
// store` staged (KindReset, ResetStore: the store and every sidecar beside
// it set aside, no reset hook), as the kernel's offline stager stages it,
// under the kit's binary ID: the next boot sets them aside and installs
// fresh.
func aboResetStoreFixture(t *testing.T, mk func(string, func(string)) crashmatrix.Fixture) crashmatrix.Fixture {
	t.Helper()
	f := mk("reset-store", nil)
	require.NoError(t, crashmatrix.Boot(t, aboStorageBuild(f), f))
	const id = "20260314T150926Z-0a1b2c3d"
	in := restorejournal.Intent{ID: id, Kind: restorejournal.KindReset, Reset: restorejournal.ResetStore, DBPath: f.DBDir}
	for _, s := range append([]string{""}, append(restorejournal.CoreSidecarSuffixes(), legacySidecarSuffixes()...)...) {
		if p := f.DBDir + s; exists(p) {
			in.Targets = append(in.Targets, restorejournal.Target{From: p, To: restorejournal.SetAsideDest(f.StateDir, f.DBDir, id, p)})
		}
	}
	require.NoError(t, crashmatrix.Stage(f, in), "fixture reset-store: stage")
	return f
}

// addCheckpointsToSweep puts beside the store at dbPath, which a first boot
// already took through its checkpoint (so the next boot takes none and P4a
// runs no garbage sweep), three entries the checkpoint sweeper's first sweep
// after readiness handles (05-storage §5S.3.12 "Retention"; §5S.4 step 15):
// a completed checkpoint past its delete_after (deleted, record then copy),
// another install's open checkpoint (released: delete_after = now + 7 days)
// and a checkpoint directory without a record (garbage). Each copy is an
// empty store, so it opens and holds no module row.
func addCheckpointsToSweep(t *testing.T, dbPath string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(dbPath), ".mediacore-checkpoints")
	const (
		expired  = "20260301T000000Z-e9b1e001"
		orphaned = "20260302T000000Z-0b1e0002"
		garbage  = "20260303T000000Z-6a7b0003"
	)
	for _, n := range []string{expired, orphaned, garbage} {
		db, err := pebble.Open(filepath.Join(dir, n, "db"), &pebble.Options{FormatMajorVersion: database.PebbleFormatMajorVersion})
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	day := 24 * time.Hour
	completed, due := crashmatrix.Now().Add(-14*day), crashmatrix.Now().Add(-7*day)
	records := map[string]string{
		expired: fmt.Sprintf(`{"install_id":"wayne-install","epoch":1,"taken_at":%q,"completed_at":%q,"delete_after":%q,"status":"completed"}`,
			completed.Format(time.RFC3339), completed.Format(time.RFC3339), due.Format(time.RFC3339)),
		orphaned: fmt.Sprintf(`{"install_id":"joker-install","epoch":1,"taken_at":%q,"status":"open"}`, completed.Format(time.RFC3339)),
	}
	for n, rec := range records {
		require.NoError(t, os.WriteFile(filepath.Join(dir, n+".json"), []byte(rec+"\n"), 0o600))
	}
}

// aboStorageBuild boots books' storage declaration over f through the kit's
// injector, with the state files serve names (the encryption key, the
// gap-fill file).
func aboStorageBuild(f crashmatrix.Fixture) func(testing.TB, *crashmatrix.Injector) error {
	return func(_ testing.TB, inj *crashmatrix.Injector) error {
		_, err := inj.New(context.Background(), app.Options{
			AppID:             AppID,
			Logger:            slog.New(slog.DiscardHandler),
			StorageStateFiles: StateFiles(f.StateDir, f.DBDir),
		}, booksStorage{})
		return err
	}
}

// booksStorage is books' module identity and storage declaration with no
// Register: what books' boot writes before readiness (see
// TestBootCrashMatrix_ABO).
type booksStorage struct{}

func (booksStorage) Manifest() module.Manifest {
	m := flipOn().Manifest()
	spec := StandaloneSpec(database.BooksSpec(nil))
	spec.Migrations = append(slices.Clone(spec.Migrations), nextBooksStep(spec.Migrations))
	return module.Manifest{ID: m.ID, Version: m.Version, DisplayName: m.DisplayName, MinCoreVersion: m.MinCoreVersion,
		DefaultEnabled: true, Storage: spec, Rewrite: m.Rewrite}
}

// nextBooksStep stands for the next versioned step a books release adds after
// R3. Every store past the upgrade floor has applied every step this build
// declares, so without it no fixture's boot has a step to run, and the
// matrix would never break the upgrade path (the pre-migration checkpoint,
// the step's batch) that the next real step takes. It writes nothing of its
// own: the step's batch carries its applied record.
func nextBooksStep(ms []storage.Migration) storage.Migration {
	return storage.Migration{
		Version: ms[len(ms)-1].Version + 1,
		Name:    "crash matrix: the next books step",
		Compat:  storage.Additive,
		Up:      func(context.Context, *storage.MigrationTx) error { return nil },
	}
}

func (booksStorage) Register(*module.Registrar) error { return nil }

// aboUnreachedLabels are the writer-table labels no ABO fixture reaches past
// the R3 upgrade floor, each with the reason. Core's own matrix
// (core/examples/hello) breaks every one of them over hello.
func aboUnreachedLabels() map[string]string {
	const (
		noLocation = "no ABO restore fixture stages beside a backup.location.json, so the swap has none to copy or put back"
		swapBack   = "ABO's restore stager opens the extracted store with this build's guard before it stages (database.VerifyStoreOpensWith), " +
			"so no ABO-staged restore holds a store the next boot refuses after the swap; hello's restore-refused fixture breaks the swap-back"
		badSlot         = "an unusable pending.json (moved aside at P0a); no ABO stager writes one, every one links a complete intent (restorejournal.CreateIntent)"
		noDataMigration = "every store past the floor has applied books' only data steps (flipshape.CutoverStepIDs; a fresh install records them done), " +
			"so no ABO boot runs one; hello's data-migration cells break the writer"
		noLevelStep = "every store past the floor is at books' last level step (books.level-4; a fresh install records it done), " +
			"so no ABO boot raises a level; hello's matrix breaks the writer"
		noM8 = "every store past the floor has run books' store rewrite (M8; a fresh install records it done), so no ABO boot runs it; " +
			"hello's m8-rewrite cells break the writer through the kernel's entry point and restoreswap's P0a"
		// The config boot's two P0 writers no ABO fixture reaches: every
		// fixture has a state directory, and none holds an unparsable boot record.
		noStateDirFixture = "every ABO fixture has its state directory already, so P0 never creates one; hello's boot-record fixtures and missing-state-dir cell break it"
		noBadBootRecord   = "no ABO fixture holds an unparsable config boot record to set aside; hello's boot-record-unparsable fixture breaks the quarantine"
	)
	out := crashmatrix.JournalUnreachedLabels()
	maps.Copy(out, crashmatrix.IdentityUnreachedLabels())
	maps.Copy(out, map[string]string{
		"config.statedir.mkdir":        noStateDirFixture,
		"config.bootrecord.quarantine": noBadBootRecord,
		"storage.levelstep.sidecars":   noLevelStep,
		"storage.levelstep.rollback":   noLevelStep,
		"storage.dm.plan":              noDataMigration,
		"storage.dm.chunk":             noDataMigration,
		"storage.dm.state":             noDataMigration,
		"storage.rewrite.state":        noM8,
		"storage.rewrite.compact":      noM8,
		"storage.rewrite.copy":         noM8,
		"storage.rewrite.close":        noM8,
		"storage.rewrite.reopen":       noM8,
		"storage.rewrite.checkpoint":   noM8,
		"swap.rewrite.stage":           noM8,
		"swap.rewrite.delete":          noM8,
		// A marker-less non-empty store is pre-R1; books' upgrade floor
		// refuses it before any write (TestPreR2StoreRefusedByR3).
		"storage.marker.batch":     "a marker-less non-empty store is pre-R1, which books' upgrade floor refuses before any write; hello's matrix breaks the marker write",
		"tasks.def.upsert":         "booksStorage boots books' storage declaration alone, which registers no task kind, so no ABO matrix boot upserts a definition snapshot; hello's matrix breaks it over hello.count",
		"storage.checkpoint.ready": "needs an upgrade whose step failed, leaving its checkpoint open, then a boot with nothing to run; no books step fails on a store past the floor",
		kernel.LabelCutoverRepair:  "books declares no cutover Repair hook past the floor (v0.233.0 ran m6.RepairMetadataCredentials on every boot); the kernel's TestIntegrationsBoot_CutoverRepairRuns breaks the writer",
		// The kit's clock is fixed (crashmatrix.Now) and a fixture's files
		// are copied into memory with the host's current time as their
		// mtime, so no scratch entry is 7 days old at a kit boot. Storage's
		// TestDryRunScratchModeAndSweep deletes one on a fake clock.
		"storage.sweeper.scratch":   "a copied fixture file's mtime is the host's clock, never 7 days before the kit's fixed clock",
		"swap.location.copy":        noLocation,
		"swap.back.location":        noLocation,
		"swap.back.mark":            swapBack,
		"swap.back.mv":              swapBack,
		"swap.back.sidecars":        swapBack,
		"swap.journal.swapped_back": swapBack,
		"swap.slot.invalid":         badSlot,
		"swap.slot.cleanup":         badSlot,
		"swap.journal.failed": "a KindCheckpoint restore whose migrations fail (DATA7-12) needs a books step that fails on a store past the floor; " +
			"no books step does (the same reason as storage.checkpoint.ready)",
		"swap.delete.remove": "a factory reset's delete entries lie off the store's filesystem (05-storage §5S.3.15) and run books' reset hook; " +
			"the matrix boots books' storage declaration without its hooks (booksStorage) on a one-filesystem host, and the hook's own tests " +
			"(reset_hook_test.go) cover its removals",
	})
	return out
}
