// file: internal/outcomes/pebble_backend.go
// version: 1.0.1
// guid: 1d6a3c58-9e47-4a2b-b0f3-5c8e2d7a9b61
// last-edited: 2026-11-29

package outcomes

import (
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// PebbleBackend is the Backend over the store's gated Pebble handle
// (PebbleStore.DB()), the same borrowing the activity and embedding stores do.
type PebbleBackend struct{ db *database.GatedDB }

// NewPebbleBackend returns a Backend over db.
func NewPebbleBackend(db *database.GatedDB) *PebbleBackend { return &PebbleBackend{db: db} }

var _ Backend = (*PebbleBackend)(nil)

// Apply implements Backend. NoSync: an outcome row is observational, and the
// store's own writes for the same stage are what carry durability.
func (b *PebbleBackend) Apply(puts []KV, deletes [][]byte) error {
	batch := b.db.NewBatch()
	defer batch.Close()
	for _, p := range puts {
		if err := batch.Set(p.Key, p.Value, nil); err != nil {
			return fmt.Errorf("outcomes: batch set: %w", err)
		}
	}
	for _, k := range deletes {
		if err := batch.Delete(k, nil); err != nil {
			return fmt.Errorf("outcomes: batch delete: %w", err)
		}
	}
	return batch.Commit(pebble.NoSync)
}

// Get implements Backend.
func (b *PebbleBackend) Get(key []byte) ([]byte, bool, error) {
	v, closer, err := b.db.Get(key)
	if err != nil {
		if err == pebble.ErrNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer closer.Close()
	return append([]byte(nil), v...), true, nil
}

// Scan implements Backend.
func (b *PebbleBackend) Scan(prefix []byte, fn func(key, value []byte) bool) error {
	iter, err := b.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return err
	}
	defer iter.Close()
	for iter.First(); iter.Valid(); iter.Next() {
		if !fn(iter.Key(), iter.Value()) {
			break
		}
	}
	return iter.Error()
}

// prefixEnd is the smallest key greater than every key with the prefix.
func prefixEnd(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		end[i]++
		if end[i] != 0 {
			return end[:i+1]
		}
	}
	return nil
}

// NewFromStore builds the ledger over the Pebble handle behind store (the
// main store, however it is wrapped; see database.AsPebbleStore), the same
// construction the activity and embedding stores use. It returns nil when store
// is not Pebble-backed (a test double): callers then keep their Noop recorder.
func NewFromStore(store any) *Ledger {
	ps := database.AsPebbleStore(store)
	if ps == nil {
		return nil
	}
	return New(NewPebbleBackend(ps.DB()), WithRetentionFunc(configRetention), WithRedactRoots(configRoots))
}

// configRetention is the retention the settings ask for (zero = the default).
func configRetention() Retention {
	r := DefaultRetention()
	if d := config.AppConfig.OutcomeRecentDays; d > 0 {
		r.Window = time.Duration(d) * 24 * time.Hour
	}
	if n := config.AppConfig.OutcomeRecentPerStage; n > 0 {
		r.MinRecent = n
	}
	return r
}

// configRoots are the configured paths whose text must never be served.
func configRoots() []string {
	return []string{config.AppConfig.RootDir}
}
