// file: internal/activity/register.go
// guid: c4d5e6f7-a8b9-0009-2345-000000000009

// Package activity — opening the activity log's store.
//
// WHY Pebble-only (TASK-22, 2026-07-03):
//   - The NutsDB→Pebble migration (T024) is complete: the
//     "activity_pebble_v1_done" backfill flag has been set on prod, so reads
//     have already been coming from Pebble with no read benefit left in
//     NutsDB. Activity is now Pebble-only — NutsDB is no longer opened here at
//     all, which also removes the process-lifetime NutsDB Close() goroutine
//     from this path (see TODO.md NUTSDB-CLOSE-GOROUTINE-LEAK).
//
// The SQLite activity backend, its Pebble-to-SQLite migration wrapper and the
// activity-sql-migration Starter were deleted in 01-P75 (owner decision D11;
// the last build with them is tagged activity-sqlite-last). An
// activity_backend of "sqlite" now fails the activitystore build with a
// message instead of being served by Pebble behind the operator's back.
//
// NewServer opens the store with OpenStore and builds the Service and its
// Writer over it (internal/server/services.go).
package activity

import (
	"fmt"
	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// OpenStore returns the activity log's store: the Pebble activity store over
// the main store, sharing its PebbleDB. It fails when cfg has no DatabasePath,
// names a backend other than Pebble, or the main store is not Pebble-backed:
// there is no fallback backend.
func OpenStore(cfg *config.Config, mainStore any) (*database.PebbleActivityStore, error) {
	if cfg.DatabasePath == "" {
		return nil, fmt.Errorf("activitystore: DatabasePath not configured")
	}
	// AsPebbleStore inside the FromStore constructor, not a bare assertion: a
	// store can be decorated (the server did so with indexedStore in NewServer
	// until 07-S3), and a bare store.(*database.PebbleStore) fails through a
	// decorator. See database/store_capability.go.
	//
	// The rollback guard for the source/type/level filter indexes (rows a
	// rolled-back build wrote without filter keys) is not run from here:
	// Server.startBackfills enqueues it as
	// maintenance.activity-filter-index-backfill {"reconcile": true} (04-P6),
	// where it shows on the Operations page, can be cancelled, and waits for
	// the store's warmup. The store remembers the seen-through mark as of this
	// construction for it (PebbleActivityStore.reconcileFrom, durable across a
	// restart).
	pas := database.NewPebbleActivityStoreFromStore(mainStore)
	if pas != nil {
		slog.Info("[activity] Pebble activity store initialised")
	}
	return checkedStore(cfg, pas)
}

// checkedStore validates the configured backend and that a Pebble activity
// store exists. Validated before the store is used: a conf that still names the
// removed SQLite backend must stop here with the reason, even on a host whose
// Pebble store is fine. Config.Validate refuses the same values at startup;
// this is the backstop for any path that opens the store without it (tests,
// tools).
func checkedStore(cfg *config.Config, pas *database.PebbleActivityStore) (*database.PebbleActivityStore, error) {
	if err := config.ValidateActivityBackend(cfg.ActivityBackend); err != nil {
		return nil, fmt.Errorf("activitystore: %w", err)
	}
	if pas == nil {
		// No more NutsDB fallback: a missing Pebble backend is a hard error
		// rather than a degraded mode.
		return nil, fmt.Errorf("activitystore: pebble activity store not available")
	}
	slog.Info("[activity] Pebble activity store wired")
	return pas, nil
}
