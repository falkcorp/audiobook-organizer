// file: core/internal/taskstore/reconcile.go
// version: 0.1.0
// guid: a70ced8e-9046-4f9f-82e9-9e9145542b66
// last-edited: 2026-11-28

package taskstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// reconcileChunk is how many index writes one batch of ReconcileIndexes holds.
const reconcileChunk = 1000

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
// run has none there), computed the way PutRun computes it.
var indexFamilies = []struct {
	name   string
	prefix func() []byte
	key    func(RunIndex) ([]byte, bool)
}{
	{"q", QueuePrefix, func(x RunIndex) ([]byte, bool) { return x.queueKey(), x.Queued }},
	{"ix/kind", func() []byte { return keys.Prefix(keys.Str(famIndex), keys.Str(ixKind)) },
		func(x RunIndex) ([]byte, bool) { return KindIndexKey(x.Kind, x.ID), true }},
	{"ix/state", func() []byte { return StateIndexPrefix("") },
		func(x RunIndex) ([]byte, bool) { return StateIndexKey(x.State, x.ID), true }},
	{"ix/done", DoneIndexPrefix, func(x RunIndex) ([]byte, bool) { return x.doneKey(), x.Terminal }},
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
func (s *Store) ReconcileIndexes(ctx context.Context, want map[string]RunIndex) (ReconcileResult, error) {
	var res ReconcileResult
	b := s.NewBatch()
	defer func() { _ = b.Close() }()
	pending := 0
	flush := func(last bool) error {
		if pending == 0 {
			return nil
		}
		d := storage.NoSync
		if last {
			d = storage.Sync
		}
		if err := b.Commit(ctx, d); err != nil {
			return fmt.Errorf("taskstore: reconcile the indexes: commit: %w", err)
		}
		_ = b.Close()
		b = s.NewBatch()
		pending = 0
		return nil
	}
	stage := func(f func() error) error {
		if err := f(); err != nil {
			return err
		}
		pending++
		if pending >= reconcileChunk {
			return flush(false)
		}
		return nil
	}

	seen := make(map[string]uint8, len(want))
	for bit, fam := range indexFamilies {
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
		}
	}
	for id, x := range want {
		for bit, fam := range indexFamilies {
			exp, has := fam.key(x)
			if !has || seen[id]&(1<<bit) != 0 {
				continue
			}
			if err := stage(func() error { return s.Set(b, exp, nil) }); err != nil {
				return res, err
			}
			res.Added++
		}
	}
	return res, flush(true)
}
