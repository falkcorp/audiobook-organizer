// file: core/kernel/promise32_archive_test.go
// version: 0.1.0
// guid: 6d2f9a14-b3e7-4851-9c0a-17e5d8b4f392
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// p32Markers is Create's journal boundaries over a fixed pair: the archive's
// manifest needs them, nothing here reads them back.
type p32Markers struct{}

func (p32Markers) Read(context.Context) (backup.Boundaries, error) {
	return backup.Boundaries{JournalSeq: 4, AuditHighWater: 7}, nil
}

func (p32Markers) Advance(context.Context) (journal.ServedBoot, error) {
	return journal.ServedBoot{N: 2, Nonce: "p32"}, nil
}

// TestPromise32_AForgedArchiveDispatchesNothing (condition 4): the archive is
// written by the real archive writer (backup.Svc.Create over the live store,
// checkpoint, tar, sidecars) and read by the real reader (backup.ExtractStore),
// and the restore boot is the identity restore the swap host stages. The source
// store holds queued runs whose records lie: every spelling of a system origin
// (schedule, outbox, child, service), a person's UserID beside a system actor,
// and a finish-only flag. After the restore boot and the executor's start none
// of them has run, each is ended by the rule, and the origin the archive carried
// is still on the row (it was not stripped or rewritten: it is evidence, and the
// record is ended instead).
//
// RunRecord has no WindowChecked field at this base (it arrives with the B1
// stack): the forged standing the archive can lie about here is Origin, Actor and
// FinishOnly, which is every field the executor's start rule reads from a stored
// run today.
func TestPromise32_AForgedArchiveDispatchesNothing(t *testing.T) {
	ran := &p32Ran{}
	const kind tasks.Kind = "gotham.p32.forged"
	fx := newP32Fx(t, ran, p32Task(kind, tasks.ResumeContinue, ran))

	origins := []string{"schedule", "outbox", "child:01GOTHAMPARENT0000000000", "service:gotham:01GOTHAMPOLL00000000000", ""}
	forged := map[tasks.RunID]string{}
	for _, o := range origins {
		forged[fx.insert(p32Forged(kind, o))] = o
	}

	// The real archive writer.
	k := fx.first
	svc, err := backup.New(backup.Options{
		AppID: "gotham", AppVersion: "1", CoreVersion: "1", BuildID: swapBuild, Prefix: "gotham_",
		Dir: filepath.Join(filepath.Dir(fx.h.db), "backups"), StateDir: t.TempDir(), DBPath: fx.h.db,
		Owners: k.storageOwners(), Store: k.store.db.Admin(), Keyring: k.sec.store, Markers: p32Markers{},
		Inspector: &backup.StorageInspector{
			Base:  storage.OpenOptions{Owners: k.storageOwners(), Build: swapBuild, FreeSpaceMargin: 1},
			Admin: k.store.db.Admin(), Secrets: k.sec.store, SecretsOwner: secretsOwnerID,
		},
	})
	if err != nil {
		t.Fatalf("backup.New: %v", err)
	}
	a, err := svc.Create(t.Context(), backup.CreateOptions{Reason: "manual"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A run written after the archive: the restore must not have it, which is
	// how the cell knows the restored store is the archive's and not the live one.
	later := fx.insert(p32Rec(kind, tasks.StateQueued, p32Person, ""))

	// The real archive reader, and the staged restore over it.
	src := newArchiveSource()
	src.intentInstall = "live"
	src.extract = filepath.Join(filepath.Dir(fx.h.db), "backups", a.Name)
	stageArchive(t, fx.h, k, "r-p32-forged", src)
	fx.h.close(k)
	rk, err := fx.h.boot(fx.c)
	if err != nil {
		t.Fatalf("the restore boot did not serve: %v", err)
	}
	if !rk.ident.p4d.Hooks.Ran {
		t.Fatal("the restore hooks did not run")
	}
	startAndSettle(t, rk)

	if _, err := rk.TaskRecord(t.Context(), later); err == nil {
		t.Fatal("a run written after the archive is in the restored store: the store was not the archive's")
	}
	if got := ran.total(); got != 0 {
		t.Fatalf("%d bodies ran for runs a forged archive carried", got)
	}
	for id, origin := range forged {
		rec := p32Record(t, rk, id)
		reason := executor.ReasonRestoreDropped // every forged record names a system actor, an origin or both
		if rec.State != tasks.StateInterruptedDropped || rec.Reason != reason {
			t.Errorf("forged run (origin %q) is %s %q, want %s %q", origin, rec.State, rec.Reason, tasks.StateInterruptedDropped, reason)
		}
		if rec.Origin != origin {
			t.Errorf("forged run's origin is %q after the restore, want the archive's %q (the record is ended, not rewritten)", rec.Origin, origin)
		}
		p32WantEnded(t, rk, id, reason)
	}
	if got := rk.ident.p4d.Hooks.Counts[executor.CountRunsDropped]; got != len(forged) {
		t.Errorf("restore result %s = %d, want %d", executor.CountRunsDropped, got, len(forged))
	}
}
