// file: core/internal/executor/restore_sweep_tally.go
// version: 0.1.0
// guid: 78830b41-1ba4-4662-80ac-e4163194f4c4
// last-edited: 2026-11-28

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// What a tally record says the sweep did to a run.
const (
	tallyEnded   = "ended"   // a run that was not terminal, now interrupted_dropped
	tallyRetired = "retired" // an undecided plan whose approval was ended
)

// tallyRun is one run's record under restoretally/<run key>/run/<id>: what the
// sweep did, staged in the batch that did it. A crash leaves the record and the
// change together or neither, so the tally is never ahead of or behind the work.
type tallyRun struct {
	Action  string `json:"action"`
	Kind    string `json:"kind"`
	System  bool   `json:"system,omitempty"`   // tallyEnded: dropped (a system origin), not interrupted
	NoEvent bool   `json:"no_event,omitempty"` // tallyEnded: by the row write alone
}

// tallyIdx is one commit of the index reconcile, under restoretally/<run key>/idx/<n>.
type tallyIdx struct {
	Removed int `json:"removed"`
	Added   int `json:"added"`
}

// countInto adds one to family, and to "<family>.<kind>" when kind parses (the
// kind is the archive's text: only a well-formed kind names a family).
func countInto(counts map[string]int, family string, kind tasks.Kind) {
	counts[family]++
	if _, err := tasks.ParseKind(string(kind)); err == nil {
		counts[family+"."+string(kind)]++
	}
}

// stageTally stages rec for run id into b. With no RunKey nothing is kept.
func (d RestoreSweepDeps) stageTally(b *storage.Batch, id tasks.RunID, rec tallyRun) error {
	if d.RunKey == "" {
		return nil
	}
	v, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode the restore tally of run %s: %w", id, err)
	}
	return d.Store.Set(b, taskstore.RestoreTallyRunKey(d.RunKey, string(id)), v)
}

// pruneOtherTallies deletes every tally record that is not this restore run's:
// the records of earlier restores (their counts were reported long ago) and any
// an archive carried. It runs before the sweep, so a crash in it leaves the next
// call to do the rest, and it commits synced.
func (d RestoreSweepDeps) pruneOtherTallies(ctx context.Context) (err error) {
	own := taskstore.RestoreTallyPrefix(d.RunKey)
	var stale [][]byte
	for kv, err := range d.Store.Scan(ctx, taskstore.RestoreTallyPrefix(""), nil, 0) {
		if err != nil {
			return fmt.Errorf("scan the restore tallies: %w", err)
		}
		if !bytes.HasPrefix(kv.Key, own) {
			stale = append(stale, slices.Clone(kv.Key))
		}
	}
	for chunk := range slices.Chunk(stale, 1000) {
		if err := func() (err error) {
			b := d.Store.NewBatch()
			defer func() { err = errors.Join(err, b.Close()) }()
			for _, k := range chunk {
				if err := d.Store.Delete(b, k); err != nil {
					return err
				}
			}
			return b.Commit(ctx, storage.Sync)
		}(); err != nil {
			return fmt.Errorf("prune the restore tallies of other restores: %w", err)
		}
	}
	return nil
}

// reconcileTally is the taskstore.ReconcileTally that stages each reconcile
// commit's counts, numbered after the commits an earlier call already made.
func (d RestoreSweepDeps) reconcileTally(ctx context.Context) (taskstore.ReconcileTally, error) {
	if d.RunKey == "" {
		return nil, nil
	}
	var next uint64
	for _, err := range d.Store.IDs(ctx, taskstore.RestoreTallyIndexPrefix(d.RunKey)) {
		if err != nil {
			return nil, fmt.Errorf("count the restore tallies of the index reconcile: %w", err)
		}
		next++
	}
	return func(b *storage.Batch, removed, added int) error {
		v, err := json.Marshal(tallyIdx{Removed: removed, Added: added})
		if err != nil {
			return err
		}
		n := next
		next++
		return d.Store.Set(b, taskstore.RestoreTallyIndexKey(d.RunKey, n), v)
	}, nil
}

// readTally is the counts of every call under d.RunKey, this one included: the
// runs it ended and retired, with the per-kind families, the runs ended without
// an event and the index entries the reconcile removed and added.
func (d RestoreSweepDeps) readTally(ctx context.Context) (map[string]int, error) {
	counts := map[string]int{}
	var removed, added int
	idxPrefix := taskstore.RestoreTallyIndexPrefix(d.RunKey)
	for kv, err := range d.Store.Scan(ctx, taskstore.RestoreTallyPrefix(d.RunKey), nil, 0) {
		if err != nil {
			return nil, fmt.Errorf("read the restore tally: %w", err)
		}
		if bytes.HasPrefix(kv.Key, idxPrefix) {
			var t tallyIdx
			if err := json.Unmarshal(kv.Value, &t); err != nil {
				return nil, fmt.Errorf("the restore tally record %x does not decode: %w", kv.Key, err)
			}
			removed, added = removed+t.Removed, added+t.Added
			continue
		}
		var t tallyRun
		if err := json.Unmarshal(kv.Value, &t); err != nil {
			return nil, fmt.Errorf("the restore tally record %x does not decode: %w", kv.Key, err)
		}
		switch t.Action {
		case tallyEnded:
			if t.System {
				countInto(counts, CountRunsDropped, tasks.Kind(t.Kind))
			} else {
				countInto(counts, CountRunsInterrupted, tasks.Kind(t.Kind))
			}
			if t.NoEvent {
				counts[CountRunsEndedNoEvent]++
			}
		case tallyRetired:
			countInto(counts, CountPlansRetired, tasks.Kind(t.Kind))
		default:
			return nil, fmt.Errorf("the restore tally record %x has the unknown action %q", kv.Key, t.Action)
		}
	}
	if removed > 0 {
		counts[CountIndexRemoved] = removed
	}
	if added > 0 {
		counts[CountIndexAdded] = added
	}
	return counts, nil
}
