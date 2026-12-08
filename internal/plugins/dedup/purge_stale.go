// file: internal/plugins/dedup/purge_stale.go
// version: 1.3.1
// guid: 7f3e1b2c-4a8d-4e1f-9c2a-3e5b8d0a1c47
// last-edited: 2026-12-06

package dedup

import (
	"context"
	"fmt"

	"github.com/falkcorp/mediacore/tasks"
)

// purgeStaleKind is rule R3's native kind for dedup.purge-stale.
const purgeStaleKind = tasks.Kind("books.dedup.purge-stale")

// purgeStaleEnv is what the purge-stale core takes from its shell (rules R2 and
// R10): the run's hooks, and the engine it reaches through the shell, never
// through a receiver.
type purgeStaleEnv struct {
	kindEnv
	Engine purgeStaleEngine
}

// purgeStaleEngine is the one engine call the core makes.
type purgeStaleEngine interface {
	PurgeStaleCandidates(ctx context.Context) (int, error)
}

// purgeStaleResult is the native run's result: how many stale candidates went.
// HEAD stored no result for this definition, so its shell drops it.
type purgeStaleResult struct {
	Deleted int `json:"deleted"`
}

// purgeStaleCore is the body of runPurgeStale, shared by both shells.
func purgeStaleCore(ctx context.Context, env purgeStaleEnv) (purgeStaleResult, error) {
	env.Progress(0, 1, "Scanning pending candidates for stale rows…")
	deleted, err := env.Engine.PurgeStaleCandidates(ctx)
	if err != nil {
		env.Logger.Error("purge stale candidates error", "error", err)
		return purgeStaleResult{}, fmt.Errorf("purge stale candidates: %w", err)
	}
	env.Progress(1, 1, fmt.Sprintf("Cleanup complete — %d stale candidate(s) removed", deleted))
	env.Logger.Info("purged stale candidates", "deleted", deleted)
	return purgeStaleResult{Deleted: deleted}, nil
}
