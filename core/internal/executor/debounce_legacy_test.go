// file: core/internal/executor/debounce_legacy_test.go
// version: 0.1.0
// guid: 3135a184-32ef-45d8-8a86-2284b6c7c423
// last-edited: 2026-11-28

package executor

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// seedLegacyBucket stores what the cutover (m4) imports for a HEAD debounce
// bucket: ONE record for the kind, Bucket "", with every pending subject in it.
func (h *harness) seedLegacyBucket(kind string, first, last time.Time, ids ...string) {
	h.t.Helper()
	refs := make([]entity.Ref, len(ids))
	for i, id := range ids {
		refs[i] = clue(id)
	}
	err := h.e.write(context.Background(), func(ctx context.Context, b *storage.Batch) error {
		return h.stores.Runs.Debounce(ctx, b, tasks.DebounceBucket{Kind: tasks.Kind(kind), Subjects: refs, First: first, Last: last})
	})
	if err != nil {
		h.t.Fatalf("seed legacy bucket: %v", err)
	}
}

// TestDebounceFlush_DrainsAnImportedMultiSubjectBucket (design cell 14): the one
// record per kind that m4 imports for a HEAD bucket (Bucket "", N subjects) is
// replaced by per-subject holds and flushed after the next boot; with a Requires
// the subjects are judged one by one, and the record is gone either way.
// Mutant: the flush reads only the "s:" rows (the drain step is skipped).
func TestDebounceFlush_DrainsAnImportedMultiSubjectBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectWaiting)
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}
		h := newHarness(t, defs, withFlushStart)
		old := time.Now().Add(-time.Hour)
		h.seedLegacyBucket("gotham.clues", old, old.Add(time.Minute), "glove", "scarf", "glove")
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		recs, subjects := h2.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("%d runs %v, want one run for the ready subject of the imported bucket", len(recs), subjects)
		}
		rows := h2.heldRowsOf("gotham.clues")
		if len(rows) != 1 || rows[0].Bucket != subjectBucket(clue("scarf")) || !rows[0].First.Equal(old) {
			t.Fatalf("rows after the drain = %+v, want the waiting subject alone, as its own row, keeping the bucket's First", rows)
		}
		req.set("scarf", tasks.SubjectReady)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if recs, subjects := h2.flushedRuns("gotham.clues"); len(recs) != 2 {
			t.Fatalf("%d runs %v, want the waiting subject dispatched once ready", len(recs), subjects)
		}
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left", len(rows))
		}
	})
}

// TestDebounceFlush_ADrainWaitsForTheReadinessGate: the drain rewrites rows, so
// while the kind's Ready signals are down it does not run either (cell 23's rule):
// the imported record is left as it was, and drained and flushed once they are up.
// Mutant: the drain runs before the readiness gate.
func TestDebounceFlush_ADrainWaitsForTheReadinessGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		reg := readyRegistry(t)
		memdb, err := reg.Register(health.Check{ID: "gotham.memdb", Title: "Gotham memdb", Readiness: true})
		if err != nil {
			t.Fatal(err)
		}
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0, "gotham.memdb"))}
		withHealth := func(o *Options) { o.flushStart, o.Health = testFlushStart, reg }
		h := newHarness(t, defs, withHealth)
		h.seedLegacyBucket("gotham.clues", time.Now().Add(-time.Hour), time.Now().Add(-time.Hour), "glove")
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		h2 := h.reboot(defs, withHealth)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 1 || rows[0].Bucket != "" {
			t.Fatalf("rows = %+v while the signal is down, want the imported record untouched", rows)
		}
		memdb.Report(health.Result{Status: health.StatusUp})
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if recs, _ := h2.flushedRuns("gotham.clues"); len(recs) != 1 {
			t.Fatalf("%d runs once the signal is up, want 1", len(recs))
		}
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left once the signal is up", len(rows))
		}
	})
}
