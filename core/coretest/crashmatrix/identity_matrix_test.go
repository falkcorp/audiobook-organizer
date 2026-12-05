// file: core/coretest/crashmatrix/identity_matrix_test.go
// version: 0.1.0
// guid: 8b5e1c37-4d92-4a60-9f1b-2c7a60d3e514
// last-edited: 2026-11-21

package crashmatrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	cpebble "github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/auth"
	backupjournal "github.com/falkcorp/mediacore/backup/journal"
	ipebble "github.com/falkcorp/mediacore/internal/pebble"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// alfred is the smallest module that makes the boot open a store: one
// keyspace and nothing else. The identity boot adds core's own owners.
type alfred struct{}

func (alfred) Manifest() module.Manifest {
	return module.Manifest{
		ID: "alfred", Version: "1.0.0", DisplayName: "Alfred", MinCoreVersion: "0.1.0", DefaultEnabled: true,
		Storage: storage.Spec{Keyspace: true},
	}
}

func (alfred) Register(*module.Registrar) error { return nil }

// identityBuild boots app.New with IdentityBoot declared (F4-08 B3's switch),
// so P4d steps 2 to 4 and P7's seeds run and every label of the identity
// boot's writers is a kill point and an error point.
func identityBuild(_ testing.TB, inj *Injector) error {
	_, err := inj.New(context.Background(), app.Options{
		AppID: "gotham", IdentityBoot: true, Logger: slog.New(slog.DiscardHandler),
	}, alfred{})
	return err
}

// identityScenario is the identity boot over two starting states: a fresh
// install (the journal, the seeds, the _system user and the first bootstrap
// token are created) and a restart over a store the identity boot already
// wrote (the journal is found, the previous boot's bootstrap token is deleted
// and a new one minted, served_boot moves).
func identityScenario(t *testing.T) Scenario {
	t.Helper()
	fresh := Fixture{Name: "wayne-manor", StateDir: t.TempDir()}
	restart := Fixture{Name: "wayne-manor-restart", StateDir: t.TempDir()}
	if err := Boot(t, identityBuild, restart); err != nil {
		t.Fatalf("building the restart fixture's first boot: %v", err)
	}
	return Scenario{Build: identityBuild, Fixtures: []Fixture{fresh, restart, revertRestore(t), offlineRestore(t), offlineRestoreCarryingDone(t)}}
}

// revertRestore is a store the identity boot wrote, with a copy of itself
// staged as a revert: P0a swaps the copy in, P4b journals the restore applied
// with its hooks owed, and P4d derives the restore (restore_derive.go), appends
// its restore line and runs the hooks, so the boot reaches the hooks' own
// commits (restore_hooked, the restore line, served_boot after the hooks).
func revertRestore(t *testing.T) Fixture {
	t.Helper()
	f := Fixture{Name: "wayne-manor-revert", StateDir: t.TempDir()}
	if err := Boot(t, identityBuild, f); err != nil {
		t.Fatalf("building the revert fixture's first boot: %v", err)
	}
	const id = "r-wayne-manor-revert"
	staged := filepath.Join(restorejournal.StagingDir(f.dbPath(), id), "main.pebble")
	copyStoreDir(t, f.dbPath(), staged)
	in := restorejournal.Intent{ID: id, Kind: restorejournal.KindRevert, Targets: []restorejournal.Target{{From: staged, To: f.dbPath()}}}
	if err := Stage(f, in); err != nil {
		t.Fatalf("staging the revert fixture's restore: %v", err)
	}
	return f
}

// offlineRestore is a store the identity boot wrote, restored offline: the
// real swapper (restoreswap.Swapper.RestoreOffline, as storage restore-offline
// runs it) places a copy of the store and journals applied_offline with the
// evidence of a store that served, and no hook runs. The journal records the
// placed store's generation, as the restore command does, and the swapper sets
// the replaced store aside, so the boot that adopts the journal finds a store it
// can prove is the placed one and a set-aside store to read: the covered path,
// TrustDone included, in its foreign shape (the restore states no journal seq, so
// the journal covers no key). The journal is open (it owes the restore
// hooks and holds no hooks.done), so the boot adopts it as its restore boot: it
// runs the hooks and writes the mark that closes the journal, the writer the
// matrix kills and fails here. A kill or an error at the mark leaves the journal
// open, and the boots after it must run the hooks again and close it, or close it
// on the run's own Done record: never skip the hooks.
func offlineRestore(t *testing.T) Fixture {
	t.Helper()
	return offlineRestoreOf(t, "wayne-manor-offline-restore", "r-wayne-manor-offline", 0, false)
}

// offlineRestoreCarryingDone is the offline restore whose archive carries a
// completion record under the very key the adopting boot gives its restore line,
// and whose journal records a generation the store does not hold, so the store
// is not provably the placed one and the record is the archive's, not this
// restore's. The boot must run the hooks anyway and never close the journal on
// that record (TrustDone): a build that trusted it would skip the hooks.
func offlineRestoreCarryingDone(t *testing.T) Fixture {
	t.Helper()
	return offlineRestoreOf(t, "wayne-manor-offline-restore-carried-done", "r-wayne-manor-offline-carried", 5, true)
}

// offlineRestoreOf builds an offline restore fixture: skew is added to the
// generation the journal records for the placed store, and carriesDone puts a
// completion record, under id's key, at every restore line seq the adopting boot
// could give its line, into the placed store.
func offlineRestoreOf(t *testing.T, name, id string, skew uint64, carriesDone bool) Fixture {
	t.Helper()
	f := Fixture{Name: name, StateDir: t.TempDir()}
	if err := Boot(t, identityBuild, f); err != nil {
		t.Fatalf("building the %s fixture's first boot: %v", name, err)
	}
	staged := filepath.Join(restorejournal.StagingDir(f.dbPath(), id), "main.pebble")
	copyStoreDir(t, f.dbPath(), staged)
	gen := storedGeneration(t, staged) + skew
	if carriesDone {
		putDoneRecords(t, staged, id)
	}
	sw, err := restoreswap.New(restoreswap.Options{StateDir: f.StateDir, BuildID: BuildID, Clock: Now, Probe: restorejournal.OSProbe()})
	if err != nil {
		t.Fatal(err)
	}
	src := restoreswap.OfflineSource{
		ID: id, Kind: restorejournal.KindArchive, Store: staged, ArchiveID: "joker-archive",
		Evidence: &restorejournal.Evidence{
			LocationFile: restorejournal.WitnessAbsent, OutgoingStore: restorejournal.WitnessAbsent, IncomingStore: restorejournal.WitnessSeen,
			IncomingInstallID: "batcave", ArchiveID: "joker-archive", DBPath: f.dbPath(), PlacedGeneration: &gen,
		},
	}
	if _, err := sw.RestoreOffline(context.Background(), f.dbPath(), "crashmatrix", src); err != nil {
		t.Fatalf("restoring the %s fixture: %v", name, err)
	}
	// The replaced store is set aside: the coverage the adopting boot reads.
	if _, err := os.Stat(restorejournal.SetAsideDest(f.StateDir, f.dbPath(), id, f.dbPath())); err != nil {
		t.Fatalf("the %s fixture has no set-aside store: %v", name, err)
	}
	return f
}

// storedGeneration is the generation (c/storage/epoch) of the closed store at
// path.
func storedGeneration(t *testing.T, path string) uint64 {
	t.Helper()
	eng, err := ipebble.Open(path, ipebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		t.Fatalf("crashmatrix: open %s: %v", path, err)
	}
	raw, closer, err := eng.DB().Get(append([]byte("c/storage/"), keys.Join(keys.Str("epoch"))...))
	if err != nil {
		t.Fatalf("crashmatrix: epoch record of %s: %v", path, errors.Join(err, eng.Close(10*time.Second)))
	}
	val := slices.Clone(raw)
	if err := errors.Join(closer.Close(), eng.Close(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Epoch uint64 `json:"epoch"`
	}
	if i := bytes.IndexByte(val, '{'); i < 0 || json.Unmarshal(val[i:], &rec) != nil {
		t.Fatalf("crashmatrix: epoch record %q of %s does not decode", val, path)
	}
	return rec.Epoch
}

// putDoneRecords writes into the closed store at path a c/backup/restore_hooked
// record for each of the first restoreLineSeqs seqs, each carrying
// restore:<id>:seq:<n>, the key the kernel's completion record of restore id's
// line n has: whichever seq the adopting boot's restore line takes, the store
// already holds a record that reads as that run's Done.
func putDoneRecords(t *testing.T, path, id string) {
	t.Helper()
	eng, err := ipebble.Open(path, ipebble.Options{})
	if err != nil {
		t.Fatalf("crashmatrix: open %s: %v", path, err)
	}
	for n := uint64(1); n <= restoreLineSeqs; n++ {
		val := fmt.Sprintf(`{"at":%q,"key":"restore:%s:seq:%d"}`, Now().UTC().Format(time.RFC3339), id, n)
		if err := eng.DB().Set([]byte(fmt.Sprintf("c/backup/restore_hooked/%020d", n)), []byte(val), cpebble.Sync); err != nil {
			t.Fatal(errors.Join(err, eng.Close(10*time.Second)))
		}
	}
	if err := eng.Close(10 * time.Second); err != nil {
		t.Fatal(err)
	}
}

// restoreLineSeqs bounds the seqs putDoneRecords covers: the journal of a fixture
// store holds a few lines when the restore boot appends its own.
const restoreLineSeqs = 32

// copyStoreDir copies the closed store at src to dst.
func copyStoreDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestIdentityBootCrashMatrix is the matrix over the identity boot: every
// durable write, rename and fsync of P4d steps 2 to 4 and P7's seed commit that
// a fault-free boot reaches is killed and failed, and the boots after it must
// reach readiness with I1 to I6 holding (F4-08 B9a; 06 section 6.5.1).
func TestIdentityBootCrashMatrix(t *testing.T) {
	Run(t, identityScenario(t))
}

// identityLabels is every label the identity boot's writers carry: the rows of
// P4d steps 2 to 4 and P7, and the journal's file labels.
func identityLabels() []string {
	return slices.Concat(
		kernel.ReapplyLabels(), kernel.HookRunLabels(), auth.BootWritesLabels(),
		[]string{rbac.LabelCommitSeeds, kernel.LabelBackupDirMkdir, auth.BootstrapTokenLabel, auth.ReadOnlyKeyLabel},
		[]string{backupjournal.LabelCreate, backupjournal.LabelHeader, backupjournal.LabelDirSync, backupjournal.LabelAppend},
		[]string{backupjournal.LabelLocationTmp, backupjournal.LabelLocationRename, backupjournal.LabelLocationDirSync, backupjournal.LabelLocationCleanup},
		[]string{restoreswap.LabelHooksMark},
		[]string{backupjournal.LabelHookRunTmp, backupjournal.LabelHookRunRename, backupjournal.LabelHookRunDirSync, backupjournal.LabelHookRunCleanup, backupjournal.LabelHookRunClear, backupjournal.LabelHookRunClearDirSync},
	)
}

// TestIdentityScenario_ReachesWhatIdentityUnreachedLabelsSaysItDoes: the split
// of IdentityUnreachedLabels is true. A label whose reason says only the flip is
// missing (identityFlipOnly) is reached by this scenario's fault-free boots; a
// label whose reason names a journal state or a restore no fixture sets up is
// reached by none of them. A label of the identity boot that is in neither set
// is a writer no fixture breaks and nothing says why.
func TestIdentityScenario_ReachesWhatIdentityUnreachedLabelsSaysItDoes(t *testing.T) {
	observed := Observed(t, identityScenario(t))
	unreached := IdentityUnreachedLabels()
	for _, l := range identityLabels() {
		reason, listed := unreached[l]
		switch {
		case !listed:
			t.Errorf("identity label %s is in no allow entry of IdentityUnreachedLabels", l)
		case reason == identityFlipOnly && !observed[l]:
			t.Errorf("label %s is allowed because no fixture declares the flip, but the identity scenario does not reach it: give it the reason that says what state it needs", l)
		case reason != identityFlipOnly && observed[l]:
			t.Errorf("label %s is reached by the identity scenario, so its reason %q is stale: use identityFlipOnly", l, reason)
		}
	}
}
