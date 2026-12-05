// file: core/kernel/restore_escape_evidence_test.go
// version: 0.1.0
// guid: 8c3f1a52-6d94-4e07-a1b8-5f2e9d7c0b34
// last-edited: 2026-11-29

package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// The escape of a failed checkpoint restore sets the failed store aside before
// it places the checkpoint's. The store that failed is the one an interrupted
// migration left rows in (a migration step stays committed when a later one
// fails, and an identity import is one of them), so what it held is what the
// escape's record must say, whichever kill point the escape was interrupted
// at. These cells put one imported user into the failed store, interrupt the
// escape at every labelled operation, rerun it, and read the record.

const escapePrevBuild = "batcomputer-r0"

// escapeHost is a host whose last boot failed a checkpoint restore, with the
// failed store holding one imported user, and the escape (the previous
// binary's restore-offline --checkpoint) ready to run under the identity
// build's config.
type escapeHost struct {
	*swapHost
	name string
	id   string
}

func newEscapeHost(t *testing.T, rows ...evRow) *escapeHost {
	t.Helper()
	const id = "r-checkpoint"
	h := newSwapHost(t)
	h.close(h.mustBoot(h.config(nil)))
	h.stage(id, restorejournal.KindCheckpoint, h.stagedCopy(id, "robin"))
	if _, err := h.boot(h.config(nil, brokenStep)); !errors.Is(err, ErrCheckpointRestoreFailedHere) {
		t.Fatalf("restore boot with a failing step = %v", err)
	}
	e := &escapeHost{swapHost: h, name: h.pointer(), id: id}
	e.putRows(rows...)
	h.ctx = bootseam.With(t.Context(), &bootseam.Seams{BuildID: escapePrevBuild})
	return e
}

// putRows lays rows into the failed store the way the failed boot's import
// left them.
func (e *escapeHost) putRows(rows ...evRow) {
	e.t.Helper()
	(&evHost{swapHost: e.swapHost, cfg: e.identity()}).seedBare(rows...)
}

func (e *escapeHost) identity() Config {
	c := e.envConfig(nil)
	c.IdentityBoot = true
	return c
}

func (e *escapeHost) escape(ctx context.Context) error {
	_, err := RestoreOffline(ctx, e.identity(), RestoreOfflineRequest{Checkpoint: e.name})
	return err
}

func (e *escapeHost) applied() *restorejournal.Evidence {
	return (&evHost{swapHost: e.swapHost}).appliedEvidence(e.id)
}

func (e *escapeHost) lastStep() string {
	recs := e.journal(e.id)
	return recs[len(recs)-1].Step
}

func (e *escapeHost) evidenceFile() string {
	return filepath.Join(restorejournal.JournalDir(e.state, e.id), "escape.evidence.json")
}

func wantOwed(t *testing.T, what string, ev *restorejournal.Evidence) {
	t.Helper()
	if ev.OutgoingStore == restorejournal.WitnessAbsent {
		t.Errorf("%s: the store replaced reads absent: %+v", what, ev)
	}
	if ev.LocationFile == restorejournal.WitnessAbsent && ev.OutgoingStore == restorejournal.WitnessAbsent && ev.IncomingStore == restorejournal.WitnessAbsent {
		t.Errorf("%s: every witness reads absent: %+v", what, ev)
	}
}

// A clean escape over a failed store that holds an imported user records the
// store as seen, with its install ID.
func TestOfflineRestoreEvidence_EscapeOfAFailedStoreWithAnImportedUser(t *testing.T) {
	e := newEscapeHost(t, importedUser)
	if err := e.escape(e.ctx); err != nil {
		t.Fatalf("escape: %v", err)
	}
	ev := e.applied()
	if ev.OutgoingStore != restorejournal.WitnessSeen || ev.OutgoingInstallID == "" {
		t.Errorf("the failed store's evidence = %+v, want seen with its install ID", ev)
	}
}

// Every labelled operation of the escape is a kill point. Whichever one the
// escape was interrupted at, its rerun records the failed store as seen: once
// the store is set aside the live path holds nothing, and a rerun that read it
// would record the one answer that clears the restore hooks.
func TestOfflineRestoreEvidence_EscapeKillMatrixKeepsTheFailedStoresFacts(t *testing.T) {
	probe := newEscapeHost(t, importedUser)
	labels := cleanLabels(t, probe.escape, escapePrevBuild, nil)
	var setAside, started int
	for nth, label := range labels {
		if skippedKill(label) {
			continue
		}
		t.Run(fmt.Sprintf("%02d-%s", nth, label), func(t *testing.T) {
			e := newEscapeHost(t, importedUser)
			wantInstall := e.installOfLive()
			if got, _ := killAt(e.escape, escapePrevBuild, nil, nth); got != label {
				t.Fatalf("killed at %q, want %q", got, label)
			}
			if e.lastStep() == restoreswap.StepAppliedOffline {
				return // the journal finished before the kill: nothing left to rerun
			}
			if _, err := os.Stat(filepath.Join(restorejournal.JournalDir(e.state, e.id), "escape.started")); err == nil {
				started++
			}
			if _, err := os.Stat(e.db); err != nil {
				setAside++
			}
			if err := e.escape(e.ctx); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			ev := e.applied()
			wantOwed(t, label, ev)
			if ev.OutgoingStore != restorejournal.WitnessSeen {
				t.Errorf("the failed store with an imported user reads %s, want seen", ev.OutgoingStore)
			}
			if ev.OutgoingInstallID != wantInstall {
				t.Errorf("the replaced store's install ID = %q, want %q (the one before any move)", ev.OutgoingInstallID, wantInstall)
			}
		})
	}
	if setAside == 0 || started == 0 {
		t.Fatalf("kill points left the failed store set aside %d times and the escape started %d times; the cell needs both", setAside, started)
	}
}

// installOfLive is the install ID of the store at the live path, read now.
func (e *escapeHost) installOfLive() string {
	e.t.Helper()
	k, err := offlineKernel(e.identity())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = k.closeOffline(e.ctx) }()
	o, err := k.liveStore(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	return o.InstallID()
}

// An escape that started with no Evidence to read (an older binary started it,
// or the file is gone or damaged) records the owed side: the store replaced
// unreadable, and no install ID.
func TestOfflineRestoreEvidence_EscapeStartedWithoutPersistedEvidence(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"missing":     os.Remove,
		"undecodable": func(p string) error { return os.WriteFile(p, []byte("{not json"), 0o600) },
		"empty":       func(p string) error { return os.WriteFile(p, nil, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEscapeHost(t, importedUser)
			// Killed at the first move: started, the evidence persisted, nothing moved.
			labels := cleanLabels(t, newEscapeHost(t, importedUser).escape, escapePrevBuild, nil)
			nth := -1
			for i, l := range labels {
				if l == "swap.escape.mv" {
					nth = i
					break
				}
			}
			if nth < 0 {
				t.Fatalf("a clean escape made no move (%v)", labels)
			}
			if got, _ := killAt(e.escape, escapePrevBuild, nil, nth); got != "swap.escape.mv" {
				t.Fatalf("killed at %q", got)
			}
			if _, err := os.Stat(e.evidenceFile()); err != nil {
				t.Fatalf("an escape that started has no persisted evidence: %v", err)
			}
			if err := damage(e.evidenceFile()); err != nil {
				t.Fatal(err)
			}
			if err := e.escape(e.ctx); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			ev := e.applied()
			// The escape does not move the location file, so the rerun's own
			// reading of it stands: the one a clean escape on a twin host takes.
			clean := newEscapeHost(t, importedUser)
			if err := clean.escape(clean.ctx); err != nil {
				t.Fatalf("the clean escape: %v", err)
			}
			wantLocation := clean.applied().LocationFile
			if wantLocation == restorejournal.WitnessUnreadable {
				t.Fatalf("the fixture's clean escape reads the location file as unreadable; the cell needs a readable one")
			}
			if ev.OutgoingStore != restorejournal.WitnessUnreadable || ev.OutgoingInstallID != "" {
				t.Errorf("an escape with no readable evidence records %+v, want the store unreadable and no install ID", ev)
			}
			if ev.LocationFile != wantLocation {
				t.Errorf("an escape with no readable evidence records the location file as %s, want %s (the rerun's own reading; the escape does not move it)", ev.LocationFile, wantLocation)
			}
		})
	}
}

// An offline restore killed after its intent was linked is finished by the next
// boot's recovery; when that boot fails the restored checkpoint, the escape
// that follows still knows what the store the restore replaced held, because
// the restore's own intent said so. The store the escape finds by then is the
// restored checkpoint's, with nothing in it.
func TestOfflineRestoreEvidence_EscapeKeepsWhatTheFailedRestoresIntentSaw(t *testing.T) {
	// A host whose upgrade failed (its checkpoint is open) and whose store
	// holds an imported user, restored from that checkpoint.
	setup := func(t *testing.T) (*swapHost, Config, func(context.Context) error) {
		h := newSwapHost(t)
		h.close(h.mustBoot(h.config(nil)))
		if _, err := h.boot(h.config(nil, brokenStep)); err == nil {
			t.Fatal("the failing upgrade booted")
		}
		name := h.pointer()
		c := h.envConfig(nil)
		c.IdentityBoot = true
		(&evHost{swapHost: h, cfg: c}).seedBare(importedUser)
		return h, c, func(ctx context.Context) error {
			_, err := RestoreOffline(ctx, c, RestoreOfflineRequest{Checkpoint: name, AcceptLoss: true})
			return err
		}
	}
	_, _, clean := setup(t)
	nth := -1
	cl := cleanLabels(t, clean, swapBuild, nil)
	for i, l := range cl {
		if l == "swap.journal.rechecked" {
			nth = i
			break
		}
	}
	if nth < 0 {
		t.Fatalf("a clean offline restore never journalled rechecked (%v)", cl)
	}
	h, c, restore := setup(t)
	// Killed once the intent is linked, before the swap moves anything.
	if got, _ := killAt(restore, swapBuild, nil, nth); got != "swap.journal.rechecked" {
		t.Fatalf("killed at %q", got)
	}
	// The next boot resumes the restore, and the checkpoint fails again.
	if _, err := h.boot(h.config(nil, brokenStep)); !errors.Is(err, ErrCheckpointRestoreFailedHere) {
		t.Fatalf("the boot that resumes the restore = %v, want ErrCheckpointRestoreFailedHere", err)
	}
	id, ok, err := restoreswap.InFlight(vfs.Default, h.state)
	if err != nil || !ok {
		t.Fatalf("no failed restore in flight: %v %v", ok, err)
	}
	h.ctx = bootseam.With(t.Context(), &bootseam.Seams{BuildID: escapePrevBuild})
	if _, err := RestoreOffline(h.ctx, c, RestoreOfflineRequest{Checkpoint: h.pointer()}); err != nil {
		t.Fatalf("escape: %v", err)
	}
	ev := (&evHost{swapHost: h}).appliedEvidence(id)
	if ev.OutgoingStore != restorejournal.WitnessSeen {
		t.Errorf("the escape's record of the store the failed restore replaced = %s, want seen (the intent's)", ev.OutgoingStore)
	}
}

// A live store that cannot be opened for a reason other than "there is none"
// (a MANIFEST that does not decode) is not absent: the restore goes ahead
// without its install ID, records it unreadable, and says so.
func TestOfflineRestoreEvidence_AStoreThatWillNotOpenIsUnreadable(t *testing.T) {
	src := newEvHost(t)
	src.seed()
	saved := src.archiveOf()

	h := newEvHost(t)
	h.seed()
	manifests, err := filepath.Glob(filepath.Join(h.db, "MANIFEST-*"))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("the store has no MANIFEST to damage: %v %v", manifests, err)
	}
	for _, m := range manifests {
		if err := os.WriteFile(m, []byte("the Joker was here"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	c := h.cfg
	c.Logger = slog.New(slog.NewTextHandler(&out, nil))
	ev := h.restoreArchiveWith(c, saved)
	if ev.OutgoingStore != restorejournal.WitnessUnreadable || ev.OutgoingInstallID != "" {
		t.Errorf("a store that will not open records %s with install ID %q, want unreadable and none", ev.OutgoingStore, ev.OutgoingInstallID)
	}
	if !strings.Contains(out.String(), "does not open read-only") {
		t.Errorf("no warning that the live store did not open; the log is %q", out.String())
	}
}
