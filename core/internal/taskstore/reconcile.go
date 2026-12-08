// file: core/internal/taskstore/reconcile.go
// version: 0.1.1
// guid: a70ced8e-9046-4f9f-82e9-9e9145542b66
// last-edited: 2026-11-28

package taskstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// reconcileChunk is how many index writes one batch of ReconcileIndexes holds.
const reconcileChunk = 1000

// ReconcileTally is called once per commit with the batch about to be committed
// and the number of entries that batch removes and adds, so the caller can stage
// a record of the work in the same commit (a crash then leaves the record and the
// work together or neither). nil is none.
type ReconcileTally func(b *storage.Batch, removed, added int) error

// ReconcileResult is what ReconcileIndexes changed.
type ReconcileResult struct {
	// Removed counts the index entries it deleted: entries no run row justifies,
	// or that name a run in another state, kind or time than its row.
	Removed int
	// Added counts the entries it wrote: derived keys a row has and the store
	// lacked.
	Added int
}

// indexFamilies are the four derived families a run row justifies: the dispatch
// queue, the kind index, the state index and the done index. key is the one
// key a run's row derives in that family (the second result is false when the
// run has none there), computed the way PutRun computes it. It is a function
// returning a fresh slice, not a package variable (03 R5).
type indexFamily struct {
	name   string
	prefix func() []byte
	key    func(RunIndex) ([]byte, bool)
}

func indexFamilies() []indexFamily {
	return []indexFamily{
		{"q", QueuePrefix, func(x RunIndex) ([]byte, bool) { return x.queueKey(), x.Queued }},
		{"ix/kind", func() []byte { return keys.Prefix(keys.Str(famIndex), keys.Str(ixKind)) },
			func(x RunIndex) ([]byte, bool) { return KindIndexKey(x.Kind, x.ID), true }},
		{"ix/state", func() []byte { return StateIndexPrefix("") },
			func(x RunIndex) ([]byte, bool) { return StateIndexKey(x.State, x.ID), true }},
		{"ix/done", DoneIndexPrefix, func(x RunIndex) ([]byte, bool) { return x.doneKey(), x.Terminal }},
	}
}

// ReconcileIndexes makes the dispatch queue and the kind, state and done
// indexes exactly what the run rows in want derive, and nothing else: an entry
// whose run is not in want, whose key is not the one its run's row derives, or
// that does not parse is deleted, and a derived key the store lacks is written.
// want is keyed by run ID; a run absent from it (a row that cannot be read) has
// no entries at all.
//
// Why it exists: the indexes are derived data that a run's own writes keep in
// step with its row (PutRun), but a store restored from an archive carries them
// as the archive held them, and nothing checked them against the rows. An entry
// no row justifies is dispatchable input (the queue is read, a pass at a time,
// from the front), so a restore reconciles them from the rows, which the
// executor treats as the evidence.
//
// It is a reconcile, not a clear and a rewrite, so a crash at any point leaves
// the families no further from the rows than before and a second call finishes
// the job; on an archive whose indexes agree with its rows it writes nothing.
// Chunks commit without a sync and the last commit syncs, which makes the
// earlier ones durable with it (one WAL). It reads each family once, in key
// order, and holds want and one bit per run and family; it is for a time no
// other writer touches the keyspace (a boot's restore hook), and does not take
// the run guard keys.
func (s *Store) ReconcileIndexes(ctx context.Context, want map[string]RunIndex, tally ReconcileTally) (ReconcileResult, error) {
	return s.reconcileIndexes(ctx, want, tally, func(ctx context.Context, b *storage.Batch, d storage.Durability) error {
		return b.Commit(ctx, d)
	})
}

// reconcileIndexes is ReconcileIndexes over commit, the one place a batch is
// committed, so a test can see the durability of each commit.
func (s *Store) reconcileIndexes(ctx context.Context, want map[string]RunIndex, tally ReconcileTally, commit func(context.Context, *storage.Batch, storage.Durability) error) (res ReconcileResult, err error) {
	b := s.NewBatch()
	defer func() { err = errors.Join(err, b.Close()) }()
	pending := 0
	var chunkRemoved, chunkAdded int // this batch's, for the tally
	flush := func(last bool) error {
		if pending == 0 {
			return nil
		}
		if tally != nil {
			if err := tally(b, chunkRemoved, chunkAdded); err != nil {
				return fmt.Errorf("taskstore: reconcile the indexes: tally: %w", err)
			}
		}
		chunkRemoved, chunkAdded = 0, 0
		d := storage.NoSync
		if last {
			d = storage.Sync
		}
		if err := commit(ctx, b, d); err != nil {
			return fmt.Errorf("taskstore: reconcile the indexes: commit: %w", err)
		}
		if err := b.Close(); err != nil {
			return fmt.Errorf("taskstore: reconcile the indexes: close a committed batch: %w", err)
		}
		b = s.NewBatch()
		pending = 0
		return nil
	}
	// A full chunk is committed when the NEXT write arrives, not when it fills: the
	// batch the walk ends on is then never empty once anything was staged, so the
	// last commit, the one that syncs and makes every earlier NoSync commit
	// durable with it, always happens. Committing at the fill left an empty final
	// batch when the number of writes was a multiple of reconcileChunk, and the
	// sweep returned with its last chunks unsynced.
	stage := func(f func() error) error {
		if pending >= reconcileChunk {
			if err := flush(false); err != nil {
				return err
			}
		}
		if err := f(); err != nil {
			return err
		}
		pending++
		return nil
	}

	seen := make(map[string]uint8, len(want))
	for bit, fam := range indexFamilies() {
		prefix := fam.prefix()
		for kv, err := range s.ks.Scan(ctx, storage.ScanOptions{Start: prefix, End: keys.PrefixEnd(prefix), KeysOnly: true}) {
			if err != nil {
				return res, fmt.Errorf("taskstore: reconcile the %s family: %w", fam.name, err)
			}
			var id string
			if seg := lastSeg(kv.Key); seg != nil {
				id = string(seg)
			}
			x, known := want[id]
			exp, has := fam.key(x)
			if known && has && bytes.Equal(exp, kv.Key) {
				seen[id] |= 1 << bit
				continue
			}
			key := slices.Clone(kv.Key)
			if err := stage(func() error { return s.Delete(b, key) }); err != nil {
				return res, err
			}
			res.Removed++
			chunkRemoved++
		}
	}
	for id, x := range want {
		for bit, fam := range indexFamilies() {
			exp, has := fam.key(x)
			if !has || seen[id]&(1<<bit) != 0 {
				continue
			}
			if err := stage(func() error { return s.Set(b, exp, nil) }); err != nil {
				return res, err
			}
			res.Added++
			chunkAdded++
		}
	}
	return res, flush(true)
}
