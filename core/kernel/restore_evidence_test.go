// file: core/kernel/restore_evidence_test.go
// version: 0.1.0
// guid: 5a9d3e71-2c48-4f06-b7d3-1e8c6a40f925
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/internal/authstore"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// An offline restore (storage restore-offline) records, on its journal, the raw
// facts the next identity boot needs to decide whether the restore hooks are
// owed: whether the host had served as the identity build (a location file),
// and whether the store it replaced and the store it placed hold what a
// serving boot leaves. These cells run the real restore over real stores and
// read the record back; they name what each fact means for a person: a
// restore of a flipped archive onto a new host, a restore of an archive from
// before the flip, a restore over a store of users imported but never served.

// evRow is one row laid by hand into a store whose identity owners are declared
// but that never served: a fresh install runs no migration step, and an
// import is the only thing that writes c/auth/ before a serving boot.
type evRow struct {
	owner storage.Owner
	key   string
}

// importedUser is a user the M3 import wrote, before any serving boot.
var importedUser = evRow{authstore.Owner, "user/dick-grayson"}

// evHost is a swapHost whose config declares the identity boot, the build the
// restore runs under.
type evHost struct {
	*swapHost
	cfg Config
}

func newEvHost(t *testing.T) *evHost {
	t.Helper()
	h := newSwapHost(t)
	c := h.envConfig(nil)
	c.IdentityBoot = true
	return &evHost{swapHost: h, cfg: c}
}

// seed boots the host's store as the identity build does: a serving boot,
// which leaves c/backup/served_boot and backup.location.json, closes it.
func (h *evHost) seed() {
	h.t.Helper()
	h.close(h.mustBoot(h.cfg))
}

// seedBare opens the host's store with the identity owners declared, writes
// rows and closes it: a store that never served, with exactly those rows.
func (h *evHost) seedBare(rows ...evRow) {
	h.t.Helper()
	if err := os.MkdirAll(h.state, 0o700); err != nil {
		h.t.Fatal(err)
	}
	k, err := offlineKernel(h.cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = k.closeOffline(h.ctx) }()
	opts, err := k.storageOptions(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	o, err := storage.Open(h.ctx, opts)
	if err != nil {
		h.t.Fatal(err)
	}
	db, err := o.Prepare(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, r := range rows {
		ks, ok := db.Keyspace(r.owner)
		if !ok {
			h.t.Fatalf("no %s keyspace", r.owner)
		}
		b := ks.NewBatch()
		// The keyspace is Serialized: a write carries an Expect on its key.
		if _, err := b.GetForUpdate(h.ctx, ks, []byte(r.key)); err != nil && !errors.Is(err, storage.ErrNotFound) {
			h.t.Fatal(err)
		}
		if err := b.In(ks).Set([]byte(r.key), []byte("{}")); err != nil {
			h.t.Fatal(err)
		}
		if err := b.Commit(h.ctx, storage.Sync); err != nil {
			h.t.Fatal(err)
		}
		_ = b.Close()
	}
	if err := db.Close(); err != nil {
		h.t.Fatal(err)
	}
}

// seedPreFlip boots the host's store as a build before the flip does: no
// identity owner is declared, so none of c/auth, c/rbac or c/backup exists.
func (h *evHost) seedPreFlip() {
	h.t.Helper()
	c := h.cfg
	c.IdentityBoot = false
	h.close(h.mustBoot(c))
}

// archiveOf is a copy of the host's store (the archive another host saved).
func (h *evHost) archiveOf() string {
	h.t.Helper()
	saved := filepath.Join(h.t.TempDir(), "archived.pebble")
	copyTree(h.t, h.db, saved)
	return saved
}

// restoreArchive restores saved over the host's store and returns the
// evidence the restore journalled on applied_offline.
func (h *evHost) restoreArchive(saved string) *restorejournal.Evidence {
	h.t.Helper()
	c := h.cfg
	c.ArchiveExtract = func(_ context.Context, _, dir string) (string, error) {
		copyTree(h.t, saved, dir)
		return "joker-archive", nil
	}
	res, err := RestoreOffline(h.ctx, c, RestoreOfflineRequest{Archive: filepath.Join(h.t.TempDir(), "joker.tar.gz"), AcceptLoss: true})
	if err != nil {
		h.t.Fatalf("RestoreOffline: %v", err)
	}
	return h.appliedEvidence(res.ID)
}

// appliedEvidence is the Evidence of restore id's applied_offline record.
func (h *evHost) appliedEvidence(id string) *restorejournal.Evidence {
	h.t.Helper()
	for _, r := range h.journal(id) {
		if r.Step == restoreswap.StepAppliedOffline {
			if r.Evidence == nil {
				h.t.Fatalf("restore %s: applied_offline carries no evidence", id)
			}
			return r.Evidence
		}
	}
	h.t.Fatalf("restore %s: no applied_offline record in %v", id, stepsOf(h.journal(id)))
	return nil
}

func wantWitnesses(t *testing.T, ev *restorejournal.Evidence, location, outgoing, incoming restorejournal.Witness) {
	t.Helper()
	if ev.LocationFile != location || ev.OutgoingStore != outgoing || ev.IncomingStore != incoming {
		t.Errorf("witnesses (location, outgoing, incoming) = (%s, %s, %s), want (%s, %s, %s)",
			ev.LocationFile, ev.OutgoingStore, ev.IncomingStore, location, outgoing, incoming)
	}
}

// Q1-a: host loss. The archive is of a host that served as the identity build;
// the host it is restored onto is new, with no store. The incoming store holds
// the serving boot's marker, and nothing else is there to find.
func TestOfflineRestoreEvidence_HostLossOfAFlippedArchive(t *testing.T) {
	src := newEvHost(t)
	src.seed()
	saved := src.archiveOf()

	h := newEvHost(t)
	h.seedPreFlip()
	ev := h.restoreArchive(saved)
	wantWitnesses(t, ev, restorejournal.WitnessAbsent, restorejournal.WitnessAbsent, restorejournal.WitnessSeen)
	if ev.ArchiveID != "joker-archive" || ev.DBPath != filepath.Clean(h.db) {
		t.Errorf("archive %q, db %q: want the intent's", ev.ArchiveID, ev.DBPath)
	}
	if ev.IncomingInstallID == "" || ev.IncomingInstallID == ev.OutgoingInstallID {
		t.Errorf("install ids incoming %q outgoing %q: want two different ones", ev.IncomingInstallID, ev.OutgoingInstallID)
	}
	if ev.PlacedGeneration == nil || *ev.PlacedGeneration == 0 {
		t.Errorf("placed generation = %v, want the placed store's", ev.PlacedGeneration)
	}
}

func (h *evHost) pendingCfg() Config {
	c := h.config(nil, caveStep(2, "bane"))
	c.ConfigOptions = config.Options{Environ: []string{}}
	c.StateDirDefault = h.state
	c.IdentityBoot = true
	return c
}

// restoreArchiveWith is restoreArchive under c.
func (h *evHost) restoreArchiveWith(c Config, saved string) *restorejournal.Evidence {
	h.t.Helper()
	c.ArchiveExtract = func(_ context.Context, _, dir string) (string, error) {
		copyTree(h.t, saved, dir)
		return "joker-archive", nil
	}
	res, err := RestoreOffline(h.ctx, c, RestoreOfflineRequest{Archive: filepath.Join(h.t.TempDir(), "joker.tar.gz"), AcceptLoss: true})
	if err != nil {
		h.t.Fatalf("RestoreOffline: %v", err)
	}
	return h.appliedEvidence(res.ID)
}

// Q1-b: a restore onto a new host (no store at the path) of an archive from
// before the flip. Nothing was ever served: the state directory has no
// location file, there is no store to read (which is "absent", not "could not
// read"), and the archive holds none of c/auth, c/rbac or c/backup.
func TestOfflineRestoreEvidence_PreFlipArchiveOnANewHost(t *testing.T) {
	src := newEvHost(t)
	src.seedPreFlip()
	saved := src.archiveOf()

	h := newEvHost(t)
	if err := os.MkdirAll(h.state, 0o700); err != nil {
		t.Fatal(err)
	}
	ev := h.restoreArchive(saved)
	wantWitnesses(t, ev, restorejournal.WitnessAbsent, restorejournal.WitnessAbsent, restorejournal.WitnessAbsent)
	if ev.OutgoingInstallID != "" {
		t.Errorf("outgoing install id %q for a host with no store", ev.OutgoingInstallID)
	}
	if ev.IncomingInstallID == "" {
		t.Error("no incoming install id")
	}
}

// Q1-c: the restore cannot read what it was asked to look for. A build that
// declares no identity owners opens both stores read-only (the open is
// tolerant), but cannot read c/auth or c/backup in either, so it says
// "unreadable", never "absent": unreadable is the side that owes the hooks.
func TestOfflineRestoreEvidence_UnreadableWhenTheBuildDoesNotDeclareTheOwners(t *testing.T) {
	src := newEvHost(t)
	src.seed()
	saved := src.archiveOf()

	h := newEvHost(t)
	h.seed()
	blind := h.cfg
	blind.IdentityBoot = false
	ev := h.restoreArchiveWith(blind, saved)
	wantWitnesses(t, ev, restorejournal.WitnessSeen, restorejournal.WitnessUnreadable, restorejournal.WitnessUnreadable)
}

// servingWitness over a store that cannot be read: the combine rule gives
// unreadable, not absent, whatever the failed reads would have found.
func TestServingWitness_AFailedReadIsUnreadable(t *testing.T) {
	h := newEvHost(t)
	h.seed()
	k, err := offlineKernel(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.closeOffline(h.ctx) }()
	o, err := k.liveStore(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := servingWitness(h.ctx, o); got != restorejournal.WitnessSeen {
		t.Fatalf("an open flipped store reads %s, want seen", got)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if got := servingWitness(h.ctx, o); got != restorejournal.WitnessUnreadable {
		t.Errorf("a closed store reads %s, want unreadable", got)
	}
}

// statFS is a filesystem whose Stat of one path fails with err.
type statFS struct {
	vfs.FS
	path string
	err  error
}

func (f statFS) Stat(name string) (vfs.FileInfo, error) {
	if name == f.path {
		return nil, f.err
	}
	return f.FS.Stat(name)
}

// W1: the location file. A stat error that is not "does not exist" is
// unreadable.
func TestLocationWitness(t *testing.T) {
	h := newEvHost(t)
	h.seed()
	k := &Kernel{cfg: h.cfg}
	path := filepath.Join(h.state, journal.LocationFile)
	if got := k.locationWitness(vfs.Default); got != restorejournal.WitnessSeen {
		t.Errorf("the serving boot's location file reads %s, want seen", got)
	}
	if got := k.locationWitness(statFS{vfs.Default, path, fs.ErrNotExist}); got != restorejournal.WitnessAbsent {
		t.Errorf("a missing location file reads %s, want absent", got)
	}
	if got := k.locationWitness(statFS{vfs.Default, path, fs.ErrPermission}); got != restorejournal.WitnessUnreadable {
		t.Errorf("a location file that cannot be stat'ed reads %s, want unreadable", got)
	}
}

// Q1-d: the store being replaced is from before the flip and has upgrade
// steps pending under this build. It is read without Offline (which refuses
// pending steps and which would hide c/auth and c/backup): a pre-flip store
// has none of them, so absent.
func TestOfflineRestoreEvidence_OutgoingStoreWithPendingSteps(t *testing.T) {
	src := newEvHost(t)
	src.seedPreFlip()
	saved := src.archiveOf()

	h := newEvHost(t)
	h.seedPreFlip()
	ev := h.restoreArchiveWith(h.pendingCfg(), saved)
	wantWitnesses(t, ev, restorejournal.WitnessAbsent, restorejournal.WitnessAbsent, restorejournal.WitnessAbsent)
}

// Q1-f: users imported by M3 (a c/auth row) and no serving boot yet: no
// c/backup/served_boot, no location file. The store being replaced still has
// accounts in it, so it is seen through c/auth.
func TestOfflineRestoreEvidence_ImportedUsersBeforeAnyServingBoot(t *testing.T) {
	src := newEvHost(t)
	src.seedPreFlip()
	saved := src.archiveOf()

	h := newEvHost(t)
	h.seedBare(importedUser)
	ev := h.restoreArchive(saved)
	wantWitnesses(t, ev, restorejournal.WitnessAbsent, restorejournal.WitnessSeen, restorejournal.WitnessAbsent)
}

// A checkpoint source states its journal seq, so it is recorded, and zero is a
// reading; an archive states none (the extractor returns only its ID), so it is
// not recorded. The audit high-water is stated by neither.
func TestOfflineRestoreEvidence_SourceJournalSeqIsRecordedOnlyWhenTheSourceStatesIt(t *testing.T) {
	t.Run("checkpoint", func(t *testing.T) {
		h := newSwapHost(t)
		name := h.completedUpgrade()
		c := h.keyed(h.config(nil))
		res, err := RestoreOffline(h.ctx, c, RestoreOfflineRequest{Checkpoint: name, AcceptLoss: true})
		if err != nil {
			t.Fatal(err)
		}
		ev := (&evHost{swapHost: h}).appliedEvidence(res.ID)
		if ev.SourceJournalSeq == nil || *ev.SourceJournalSeq != 0 {
			t.Errorf("a checkpoint's journal seq = %v, want a recorded 0", ev.SourceJournalSeq)
		}
		if ev.SourceAuditHighWater != nil {
			t.Errorf("audit high-water = %v, want not recorded", *ev.SourceAuditHighWater)
		}
	})
	t.Run("archive", func(t *testing.T) {
		src := newEvHost(t)
		src.seedPreFlip()
		h := newEvHost(t)
		h.seedPreFlip()
		ev := h.restoreArchive(src.archiveOf())
		if ev.SourceJournalSeq != nil || ev.SourceAuditHighWater != nil {
			t.Errorf("an archive's journal seq and audit high-water = %v, %v, want both not recorded", ev.SourceJournalSeq, ev.SourceAuditHighWater)
		}
	})
}

// The escape of a failed checkpoint restore records its evidence too, on the
// applied_offline record that finishes it: the facts it states (the
// checkpoint's journal seq, the db path) are there, and under a build that
// declares no identity owners the checkpoint's store reads unreadable.
func TestOfflineRestoreEvidence_EscapeRecordsItsEvidence(t *testing.T) {
	h := newSwapHost(t)
	h.close(h.mustBoot(h.config(nil)))
	const id = "r-checkpoint"
	h.stage(id, restorejournal.KindCheckpoint, h.stagedCopy(id, "robin"))
	if _, err := h.boot(h.config(nil, brokenStep)); !errors.Is(err, ErrCheckpointRestoreFailedHere) {
		t.Fatalf("restore boot with a failing step = %v", err)
	}
	name := h.pointer()
	prev := bootseam.With(t.Context(), &bootseam.Seams{BuildID: "batcomputer-r0"})
	res, err := RestoreOffline(prev, h.config(nil), RestoreOfflineRequest{Checkpoint: name})
	if err != nil || !res.Escaped {
		t.Fatalf("the previous binary's escape = %+v, %v", res, err)
	}
	ev := (&evHost{swapHost: h}).appliedEvidence(id)
	if ev.IncomingStore != restorejournal.WitnessUnreadable {
		t.Errorf("an escape's incoming store = %s, want unreadable", ev.IncomingStore)
	}
	if ev.SourceJournalSeq == nil || ev.DBPath != filepath.Clean(h.db) {
		t.Errorf("an escape's evidence = %+v, want its seq and db path recorded", ev)
	}
}

// The rerun of an interrupted escape, once the checkpoint's store copy has
// been placed, does not open it again: its incoming store reads unreadable.
// While the copy is still there the rerun reads it, and under a build that
// declares the identity owners a pre-flip copy reads absent, so the two are
// told apart. Every kill point of the escape is run, and the record the rerun
// writes must say the one that happened.
func TestOfflineRestoreEvidence_EscapeRerunAfterThePlacement(t *testing.T) {
	const id, prevBuild = "r-checkpoint", "batcomputer-r0"
	setup := func(t *testing.T) (*swapHost, string, func(context.Context) error) {
		h := newSwapHost(t)
		h.close(h.mustBoot(h.config(nil)))
		h.stage(id, restorejournal.KindCheckpoint, h.stagedCopy(id, "robin"))
		if _, err := h.boot(h.config(nil, brokenStep)); !errors.Is(err, ErrCheckpointRestoreFailedHere) {
			t.Fatalf("restore boot with a failing step = %v", err)
		}
		h.ctx = bootseam.With(t.Context(), &bootseam.Seams{BuildID: prevBuild})
		name := h.pointer()
		c := h.envConfig(nil)
		c.IdentityBoot = true
		return h, name, func(ctx context.Context) error {
			_, err := RestoreOffline(ctx, c, RestoreOfflineRequest{Checkpoint: name})
			return err
		}
	}
	h0, _, run0 := setup(t)
	_ = h0
	labels := cleanLabels(t, run0, prevBuild, nil)
	var placed, notPlaced int
	for nth, label := range labels {
		if skippedKill(label) {
			continue
		}
		t.Run(fmt.Sprintf("%02d-%s", nth, label), func(t *testing.T) {
			h, name, run := setup(t)
			if got, _ := killAt(run, prevBuild, nil, nth); got != label {
				t.Fatalf("killed at %q, want %q", got, label)
			}
			if recs := h.journal(id); recs[len(recs)-1].Step == restoreswap.StepAppliedOffline {
				return // killed after the journal finished: nothing left to rerun
			}
			_, serr := os.Stat(filepath.Join(filepath.Dir(h.db), ".mediacore-checkpoints", name, "db"))
			copyThere := serr == nil
			if err := run(h.ctx); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			ev := (&evHost{swapHost: h}).appliedEvidence(id)
			want := restorejournal.WitnessUnreadable
			if copyThere {
				want = restorejournal.WitnessAbsent
				notPlaced++
			} else {
				placed++
			}
			if ev.IncomingStore != want {
				t.Errorf("incoming store = %s with the checkpoint's copy present = %v, want %s", ev.IncomingStore, copyThere, want)
			}
		})
	}
	if placed == 0 || notPlaced == 0 {
		t.Fatalf("kill points left the copy placed %d times and not placed %d times; the cell needs both", placed, notPlaced)
	}
}

// An offline restore killed after its intent was linked is finished by the next
// boot's P0a, and the marker_written record that boot writes carries the
// evidence the restore gathered, because the intent did.
func TestOfflineRestoreEvidence_SurvivesAnInterruptedRestore(t *testing.T) {
	setup := func(t *testing.T) (*evHost, string, func(context.Context) error) {
		src := newEvHost(t)
		src.seedPreFlip()
		saved := src.archiveOf()
		h := newEvHost(t)
		h.seedPreFlip()
		c := h.cfg
		c.IdentityBoot = false
		c.ArchiveExtract = func(_ context.Context, _, dir string) (string, error) {
			copyTree(t, saved, dir)
			return "joker-archive", nil
		}
		arch := filepath.Join(t.TempDir(), "joker.tar.gz")
		return h, arch, func(ctx context.Context) error {
			_, err := RestoreOffline(ctx, c, RestoreOfflineRequest{Archive: arch, AcceptLoss: true})
			return err
		}
	}
	h0, _, run0 := setup(t)
	labels := cleanLabels(t, run0, swapBuild, nil)
	_ = h0
	resumed := 0
	for nth, label := range labels {
		if skippedKill(label) {
			continue
		}
		t.Run(fmt.Sprintf("%02d-%s", nth, label), func(t *testing.T) {
			h, _, run := setup(t)
			if got, _ := killAt(run, swapBuild, nil, nth); got != label {
				t.Fatalf("killed at %q, want %q", got, label)
			}
			noIdent := h.cfg
			noIdent.IdentityBoot = false
			h.close(h.mustBoot(noIdent))
			entries, _ := os.ReadDir(filepath.Join(h.state, "restore"))
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				recs, err := restoreswap.ReadJournal(vfs.Default, h.state, e.Name())
				if err != nil {
					continue
				}
				for _, r := range recs {
					if r.Step != restoreswap.StepMarkerWritten || !r.HooksOwed {
						continue
					}
					resumed++
					if r.Evidence == nil || r.Evidence.ArchiveID != "joker-archive" || r.Evidence.DBPath != filepath.Clean(h.db) {
						t.Errorf("marker_written after %s carries %+v, want the restore's evidence", label, r.Evidence)
					}
				}
			}
		})
	}
	if resumed == 0 {
		t.Fatal("no kill point left a restore for the next boot to finish; the cell proves nothing")
	}
}

// TestOfflineHooksOwed_ReadOnTheNextBootIsPRB is a dated reminder, not a check
// of behaviour. This change (PR A) only records the facts an offline restore
// saw; nothing reads them at boot and nothing decides, so a restore onto a new
// host still runs no restore hook. PR B (the boot read and the closure of
// deploy precondition 9) reads them on the next identity boot. It deletes this
// test. If PR B has not landed by the date below, the facts are being recorded
// for nobody and the deploy that this lane gates is blocked on it.
func TestOfflineHooksOwed_ReadOnTheNextBootIsPRB(t *testing.T) {
	// It trips from 2026-12-04 00:00 UTC, the day after the stated date.
	due := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	if !time.Now().UTC().Before(due) {
		t.Fatalf("it is past 2026-12-03 and the offline restore evidence is still read by nothing: land PR B (the next-boot read and the closure of deploy precondition 9) and delete this test, " +
			"or move the date with the lane lead's say-so")
	}
}
