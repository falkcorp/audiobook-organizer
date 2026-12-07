// file: internal/books/cutover/m4/reconciled_test.go
// version: 1.0.0
// guid: 71be37b1-5b1a-4737-bf24-5d4d7d8ac705
// last-edited: 2026-12-07

package m4_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// withRealReconcile makes the rig's reconcile the store's own projection
// (store.ProjectOpsV3ForCutover) over its legacy range.
func withRealReconcile(r *rig) { r.realReconcile = true }

// v2OpRow is an opv2:op: row as HEAD wrote it: queued at the rig's epoch,
// finished an hour later.
func v2OpRow(id, def, status string) string {
	return `{"ID":"` + id + `","DefID":"` + def + `","Status":"` + status + `","Priority":0,"QueuedAt":"` +
		epoch.Format(time.RFC3339Nano) + `","CompletedAt":"` + epoch.Add(time.Hour).Format(time.RFC3339Nano) + `"}`
}

// The three shapes HEAD's boot reconcile repairs, booted through M4 with the
// ops claims retired (the production-shaped store's failure, 2026-12-07: the
// reconcile's repair was a Set under a retired claim, and the boot stopped).
// Each is imported as HEAD's reconcile would have left it, and nothing is left
// in the source.

// A v3 record that disagrees with its v2 row is imported as rebuilt from the
// row.
func TestCutover_ReconcileRebuildsAStaleRecordInMemory(t *testing.T) {
	id := runID(1)
	r := newRig(t, withRealReconcile,
		withRuns(nil, runSpec{id: id, def: "library.scan", st: "queued", evts: 1, mutateRec: func(r *store.RunRecord) { r.EventSeq = 1 }}),
		withRaw(map[string]string{"opv2:op:" + id: v2OpRow(id, "library.scan", "completed")}))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if len(s.Left) != 0 {
			t.Fatalf("source rows left: %v", keysOf(s.Left))
		}
		if len(s.Quarantine) != 0 {
			t.Fatalf("quarantined: %+v", s.Quarantine)
		}
		rec, err := s.Stores.Runs.Get(ctx, tasks.RunID(id))
		if err != nil {
			t.Fatal(err)
		}
		if rec.State != tasks.StateSucceeded {
			t.Errorf("imported state %q: the stored record (queued) was imported, not the one rebuilt from the v2 row (completed)", rec.State)
		}
	})
}

// A v2 row with no v3 record is imported: its v3 record exists only in the
// projection, so the v2 row drives the import.
func TestCutover_ReconcileImportsAV2RowWithNoRecord(t *testing.T) {
	id := runID(2)
	r := newRig(t, withRealReconcile, withRaw(map[string]string{"opv2:op:" + id: v2OpRow(id, "library.scan", "failed")}))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if len(s.Left) != 0 {
			t.Fatalf("source rows left: %v", keysOf(s.Left))
		}
		if len(s.Quarantine) != 0 {
			t.Fatalf("quarantined: %+v", s.Quarantine)
		}
		rec, err := s.Stores.Runs.Get(ctx, tasks.RunID(id))
		if err != nil {
			t.Fatalf("the run only the reconcile builds was not imported: %v", err)
		}
		if rec.State != tasks.StateFailed {
			t.Errorf("imported state %q, want failed (the v2 row's)", rec.State)
		}
	})
}

// A v3 run whose v2 row is gone (it was mirrored once: its progress names a
// row hash) is dropped, as HEAD's reconcile deletes it.
func TestCutover_ReconcileDropsAnOrphanRun(t *testing.T) {
	id := runID(3)
	r := newRig(t, withRealReconcile,
		withRuns(nil, runSpec{id: id, def: "library.scan", st: "succeeded", evts: 2, logs: 1}),
		withRaw(map[string]string{"opv3:prog:" + id: `{"progress":{"done":1},"v2_row_hash":"0123456789abcdef0123456789abcdef"}`}))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if len(s.Left) != 0 {
			t.Fatalf("source rows left: %v", keysOf(s.Left))
		}
		for _, q := range s.Quarantine {
			if strings.HasPrefix(q.Key, "opv3:") {
				t.Errorf("an orphan's v3 row was set aside, not dropped: %s", q.Key)
			}
		}
		if _, err := s.Stores.Runs.Get(ctx, tasks.RunID(id)); err == nil {
			t.Error("the orphan run was imported")
		} else if !errors.Is(err, tasks.ErrRunNotFound) && !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("reading the orphan run: %v", err)
		}
	})
}

// A store whose records all agree reconciles to nothing: the step reads the
// legacy range itself.
func TestCutover_ReconcileOfACurrentStoreIsEmpty(t *testing.T) {
	r := newRig(t, withRealReconcile, withRuns(nil, runSpec{id: runID(4), def: "library.scan", st: "queued"}))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if len(s.Left) != 0 {
			t.Fatalf("source rows left: %v", keysOf(s.Left))
		}
	})
	if strings.Contains(r.logs.String(), "disagree with their v2 rows") {
		t.Error("a store with no v2 rows read through a reconcile overlay")
	}
}
