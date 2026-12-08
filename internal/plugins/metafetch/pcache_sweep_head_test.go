// file: internal/plugins/metafetch/pcache_sweep_head_test.go
// version: 1.0.0
// guid: 4a052190-17dc-44d7-a8c3-25eb6c3b78c5
// last-edited: 2026-12-07

package metafetch

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type pcacheSweepParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

// pcacheSweepStore is the raw key space plus the one library read the
// pointer-row check needs.
type pcacheSweepStore interface {
	database.RawKVStore
	GetBookByID(id string) (*database.Book, error)
}

// headPCacheSweepWriter is HEAD's write for the core: the raw store's batch delete.
type headPCacheSweepWriter struct{ store pcacheSweepStore }

func (h headPCacheSweepWriter) DeleteRawBatch(keys []string) error {
	return h.store.DeleteRawBatch(keys)
}
