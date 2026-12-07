// file: core/kernel/promise32_archive_test.go
// version: 0.1.0
// guid: 6d2f9a14-b3e7-4851-9c0a-17e5d8b4f392
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/taskstore"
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

// restoreThroughTheArchive writes the live store with the real archive writer
// (backup.Svc.Create: checkpoint, tar, sidecars), calls afterArchive (a run it
// writes is not in the archive), stages the real archive reader's restore over
// the host and returns the identity restore boot, which has run its hooks. The
// tasks are not started: StartTasks is the caller's.
func (fx *p32Fx) restoreThroughTheArchive(t *testing.T, id string, afterArchive func()) *Kernel {
	t.Helper()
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
	if afterArchive != nil {
		afterArchive()
	}

	// The real archive reader, and the staged restore over it.
	src := newArchiveSource()
	src.intentInstall = "live"
	src.extract = filepath.Join(filepath.Dir(fx.h.db), "backups", a.Name)
	stageArchive(t, fx.h, k, id, src)
	fx.h.close(k)
	rk, err := fx.h.boot(fx.c)
	if err != nil {
		t.Fatalf("the restore boot did not serve: %v", err)
	}
	if !rk.ident.p4d.Hooks.Ran {
		t.Fatal("the restore hooks did not run")
	}
	return rk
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

	// A run written after the archive: the restore must not have it, which is
	// how the cell knows the restored store is the archive's and not the live one.
	var later tasks.RunID
	rk := fx.restoreThroughTheArchive(t, "r-p32-forged", func() {
		later = fx.insert(p32Rec(kind, tasks.StateQueued, p32Person, ""))
	})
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

// TestPromise32_AnArchivedPlanIsNotApprovableAfterARestore: the archive, written
// and read by the real archive path, carries a succeeded Preview plan that
// finished a minute before it was taken, well inside the plan age limit. After the
// restore the plan was computed against a store that is gone, so approving it is
// refused with the reason the plan's listing shows, and no apply run exists. A
// plan taken after the restore is approvable (the control).
func TestPromise32_AnArchivedPlanIsNotApprovableAfterARestore(t *testing.T) {
	ran := &p32Ran{}
	const fix tasks.Kind = "gotham.p32.relocate"
	fx := newP32Fx(t, ran, p32Fixer(fix, ran))
	plan := p32Rec(fix, tasks.StateSucceeded, p32Person, "")
	plan.Mode = tasks.ModePreview
	plan.Finished = time.Now().Add(-time.Minute)
	planID := fx.insert(plan)

	rk := fx.restoreThroughTheArchive(t, "r-p32-plan", nil)
	startAndSettle(t, rk)

	const literal = "dropped by a restore; run the preview again"
	if rec := p32Record(t, rk, planID); rec.State != tasks.StateSucceeded || rec.Reason != literal {
		t.Errorf("the restored plan is %s %q, want %s with the listing reason %q", rec.State, rec.Reason, tasks.StateSucceeded, literal)
	}
	who := asHolding(t.Context(), p32Start, p32Approve)
	err := rk.tasks.exec.Approve(who, planID, tasks.ApproveRequest{Rows: []string{"harley"}})
	if !errors.Is(err, executor.ErrPlanRejected) || !strings.Contains(err.Error(), literal) {
		t.Fatalf("Approve of the restored plan = %v, want ErrPlanRejected naming %q", err, literal)
	}
	for r, lerr := range rk.tasks.stores.Runs.List(t.Context(), tasks.RunQuery{}) {
		if lerr != nil {
			t.Fatal(lerr)
		}
		if r.PlanRef == planID {
			t.Errorf("run %s applies the restored plan", r.ID)
		}
	}
	if got := ran.total(); got != 0 {
		t.Errorf("%d bodies ran for a restored plan", got)
	}
	if got := rk.ident.p4d.Hooks.Counts[executor.CountPlansRetired]; got != 1 {
		t.Errorf("restore result %s = %d, want 1", executor.CountPlansRetired, got)
	}

	ref, err := rk.TaskClient().Start(who, fix, tasks.StartRequest{Mode: tasks.ModeRequestPreview})
	if err != nil {
		t.Fatalf("a preview after the restore: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if p32Record(t, rk, ref.ID).State == tasks.StateSucceeded {
			break
		}
	}
	if err := rk.tasks.exec.Approve(who, ref.ID, tasks.ApproveRequest{Rows: []string{"harley"}}); err != nil {
		t.Errorf("Approve of a plan taken after the restore = %v, want it approved", err)
	}
}

// TestPromise32_ForgedQueueEntriesInAnArchiveDoNotStarveARealRun: the archive
// carries a top-priority queue entry for each of more runs than a dispatch pass
// reads (1000), each naming a terminal run whose row exists, so each would fill a
// slot of the pass. The restore reconciles the queue from the rows, and a run
// started after the restore is dispatched and runs.
func TestPromise32_ForgedQueueEntriesInAnArchiveDoNotStarveARealRun(t *testing.T) {
	ran := &p32Ran{}
	const kind tasks.Kind = "gotham.p32.starve"
	fx := newP32Fx(t, ran, p32Task(kind, tasks.ResumeContinue, ran))
	const forged = 1100
	ctx := t.Context()
	st := fx.first.tasks.st
	runs := fx.first.tasks.stores.Runs
	for start := 0; start < forged; start += 100 {
		if err := fx.first.commitTaskBatch(ctx, func(b *storage.Batch) error {
			for range 100 {
				id, err := runs.NewID(ctx)
				if err != nil {
					return err
				}
				rec := p32Rec(kind, tasks.StateSucceeded, p32Person, "")
				rec.ID = id
				if err := runs.Insert(ctx, b, rec); err != nil {
					return err
				}
				if err := st.Set(b, taskstore.QueueKey(255, p32Created, string(id)), nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	rk := fx.restoreThroughTheArchive(t, "r-p32-starve", nil)
	n := 0
	for _, err := range rk.tasks.st.IDs(ctx, taskstore.QueuePrefix()) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 0 {
		t.Fatalf("%d queue entries survived the restore, want none: every run in the archive is terminal", n)
	}
	if got := rk.ident.p4d.Hooks.Counts[executor.CountIndexRemoved]; got != forged {
		t.Errorf("restore result %s = %d, want %d", executor.CountIndexRemoved, got, forged)
	}
	if err := rk.startTasks(ctx); err != nil {
		t.Fatalf("StartTasks: %v", err)
	}
	ref, err := rk.TaskClient().Start(asHolding(ctx, p32Start), kind, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start after the restore: %v", err)
	}
	// The body counts itself before the executor writes the run's terminal row, so
	// wait for the row: a wait on the count alone reads the row mid-write under -race.
	for deadline := time.Now().Add(10 * time.Second); p32Record(t, rk, ref.ID).State != tasks.StateSucceeded && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if got, state := ran.get(kind), p32Record(t, rk, ref.ID).State; got != 1 || state != tasks.StateSucceeded {
		t.Errorf("a run started after the restore did not run: ran %d, state %s", got, state)
	}
}
