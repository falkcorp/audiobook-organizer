// file: core/internal/taskstore/reconcile_test.go
// version: 0.1.0
// guid: 4337c28e-25f0-4ebf-9bd3-e7e20c313e5e
// last-edited: 2026-11-28

package taskstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// indexKeySet is every key of the queue and the three indexes.
func indexKeySet(t *testing.T, st *Store) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, f := range indexFamilies() {
		for kv, err := range st.Scan(t.Context(), f.prefix(), nil, 0) {
			if err != nil {
				t.Fatal(err)
			}
			out[string(kv.Key)] = true
		}
	}
	return out
}

// stageRuns writes each run's row and derived keys through PutRun, the way the
// store's own writers do.
func stageRuns(t *testing.T, st *Store, runs ...RunIndex) {
	t.Helper()
	ctx := t.Context()
	b := st.NewBatch()
	defer func() { _ = b.Close() }()
	for _, x := range runs {
		if _, _, err := st.ReadForUpdate(ctx, b, RunKey(x.ID)); err != nil {
			t.Fatal(err)
		}
		if err := st.PutRun(b, []byte("row"), nil, x); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
}

func deriveKeys(runs ...RunIndex) map[string]bool {
	out := map[string]bool{}
	for _, x := range runs {
		for _, f := range indexFamilies() {
			if k, has := f.key(x); has {
				out[string(k)] = true
			}
		}
	}
	return out
}

// TestReconcileIndexes_AnIndexTheWritersBuiltNeedsNothing: runs written through
// PutRun (queued with a priority and an enqueue time, running, terminal) derive
// exactly the keys ReconcileIndexes derives from the same RunIndex, so it
// changes nothing on a store whose indexes agree with its rows.
func TestReconcileIndexes_AnIndexTheWritersBuiltNeedsNothing(t *testing.T) {
	st := boot(t)
	at := t0()
	runs := []RunIndex{
		{ID: "01BATWING", Kind: "gotham.patrol", State: "queued", Queued: true, Priority: 3, Enqueued: at},
		{ID: "01ROBIN", Kind: "gotham.patrol", State: "running", Priority: 2, Enqueued: at.Add(time.Second)},
		{ID: "01NIGHT", Kind: "gotham.audit", State: "succeeded", Terminal: true, Finished: at.Add(time.Hour), Enqueued: at},
		{ID: "01CATWMN", Kind: "gotham.audit", State: "failed", Terminal: true, Finished: at.Add(2 * time.Hour), Enqueued: at},
	}
	stageRuns(t, st, runs...)
	want := map[string]RunIndex{}
	for _, x := range runs {
		want[x.ID] = x
	}
	res, err := st.ReconcileIndexes(t.Context(), want, nil)
	if err != nil || res != (ReconcileResult{}) {
		t.Fatalf("ReconcileIndexes = %+v, %v, want nothing to change", res, err)
	}
	if got := indexKeySet(t, st); len(got) != len(deriveKeys(runs...)) {
		t.Fatalf("the store holds %d index keys, want %d", len(got), len(deriveKeys(runs...)))
	}
}

// TestReconcileIndexes_RemovesWhatNoRowJustifiesAndWritesWhatARowDerives: a queue
// entry of a terminal run, an entry of a run with no row, an entry under the wrong
// time, kind or state, and keys that do not parse are deleted; a missing derived
// key is written; a run that is not in want (a row that cannot be read) keeps
// nothing; a second call changes nothing; and more entries than a batch holds
// are all removed.
func TestReconcileIndexes_RemovesWhatNoRowJustifiesAndWritesWhatARowDerives(t *testing.T) {
	st := boot(t)
	ctx := t.Context()
	at := t0()
	good := RunIndex{ID: "01NIGHT", Kind: "gotham.audit", State: "succeeded", Terminal: true, Finished: at.Add(time.Hour), Enqueued: at}
	queued := RunIndex{ID: "01BATWING", Kind: "gotham.patrol", State: "queued", Queued: true, Priority: 3, Enqueued: at}
	hidden := RunIndex{ID: "01HIDDEN", Kind: "gotham.audit", State: "queued", Queued: true, Priority: 3, Enqueued: at}
	stageRuns(t, st, good, queued, hidden)

	b := st.NewBatch()
	for _, k := range [][]byte{
		QueueKey(255, at, good.ID),                   // a queue entry of a terminal run
		QueueKey(255, at, "01NOROW"),                 // a run with no row
		QueueKey(0, at, queued.ID),                   // the queued run under another priority
		StateIndexKey("running", good.ID),            // the wrong state
		KindIndexKey("gotham.elsewhere", good.ID),    // the wrong kind
		DoneIndexKey(at.Add(2*time.Hour), good.ID),   // the wrong time
		keys.Join(keys.Str("ix"), keys.Str("state")), // a key that is not an index key
		append(QueuePrefix(), 0xff, 0xff),            // a key that does not split
		StateIndexKey("queued", "01NOROW"),           // a state entry of a run with no row
	} {
		if err := st.Set(b, k, nil); err != nil {
			t.Fatal(err)
		}
	}
	// A derived key the store lacks.
	if err := st.Delete(b, KindIndexKey(queued.Kind, queued.ID)); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	want := map[string]RunIndex{good.ID: good, queued.ID: queued} // hidden is not in want
	res, err := st.ReconcileIndexes(ctx, want, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 9 forged keys, plus the 4 entries hidden's row derived (queue, kind, state: 3).
	if res.Removed != 9+3 || res.Added != 1 {
		t.Fatalf("ReconcileIndexes = %+v, want 12 removed (9 forged, 3 of the run that is not in want) and 1 added", res)
	}
	got, wantKeys := indexKeySet(t, st), deriveKeys(good, queued)
	for k := range wantKeys {
		if !got[k] {
			t.Errorf("a derived key is missing: %q", k)
		}
	}
	for k := range got {
		if !wantKeys[k] {
			t.Errorf("an unjustified key survived: %q", k)
		}
	}
	if again, err := st.ReconcileIndexes(ctx, want, nil); err != nil || again != (ReconcileResult{}) {
		t.Fatalf("a second reconcile = %+v, %v, want nothing", again, err)
	}

	// More forged entries than one batch holds.
	const many = 2*reconcileChunk + 37
	for i := 0; i < many; i += reconcileChunk {
		b := st.NewBatch()
		for j := i; j < min(i+reconcileChunk, many); j++ {
			if err := st.Set(b, QueueKey(255, at.Add(time.Duration(j)*time.Second), fmt.Sprintf("01FORGED%019d", j)), nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Commit(ctx, storage.Sync); err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
	}
	res, err = st.ReconcileIndexes(ctx, want, nil)
	if err != nil || res.Removed != many || res.Added != 0 {
		t.Fatalf("ReconcileIndexes over %d forged entries = %+v, %v", many, res, err)
	}
}

// TestReconcileIndexes_TheLastCommitIsAlwaysTheSyncedOne: the reconcile commits
// in chunks without a sync and relies on its last commit, which syncs, to make
// the others durable. The last commit must exist whatever the number of writes
// is: zero changes need none, and a count that is an exact multiple of the
// chunk size once left an empty final batch and so no sync at all.
func TestReconcileIndexes_TheLastCommitIsAlwaysTheSyncedOne(t *testing.T) {
	for _, n := range []int{0, 1, reconcileChunk - 1, reconcileChunk, reconcileChunk + 1, 2 * reconcileChunk, 2*reconcileChunk + 1} {
		t.Run(fmt.Sprintf("%d forged entries", n), func(t *testing.T) {
			st := boot(t)
			ctx := t.Context()
			b := st.NewBatch()
			for i := range n {
				if err := st.Set(b, StateIndexKey("queued", fmt.Sprintf("01FORGED%05d", i)), nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Commit(ctx, storage.Sync); err != nil {
				t.Fatal(err)
			}
			_ = b.Close()
			var modes []storage.Durability
			res, err := st.reconcileIndexes(ctx, nil, nil, func(ctx context.Context, b *storage.Batch, d storage.Durability) error {
				modes = append(modes, d)
				return b.Commit(ctx, d)
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Removed != n {
				t.Fatalf("removed %d, want %d", res.Removed, n)
			}
			if n == 0 {
				if len(modes) != 0 {
					t.Fatalf("a reconcile with nothing to change committed %v", modes)
				}
				return
			}
			if wantN := (n + reconcileChunk - 1) / reconcileChunk; len(modes) != wantN {
				t.Fatalf("%d commits %v, want %d", len(modes), modes, wantN)
			}
			if last := modes[len(modes)-1]; last != storage.Sync {
				t.Fatalf("the last commit is %v, not Sync: the earlier chunks are not durable", last)
			}
			for _, d := range modes[:len(modes)-1] {
				if d != storage.NoSync {
					t.Fatalf("an earlier chunk committed %v, want NoSync", d)
				}
			}
		})
	}
}
