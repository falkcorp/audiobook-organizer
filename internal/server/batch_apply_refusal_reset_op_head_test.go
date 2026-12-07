// file: internal/server/batch_apply_refusal_reset_op_head_test.go
// version: 1.0.0
// guid: e8b61075-893d-42ad-b525-5034cf82c39b
// last-edited: 2026-12-07
//
// metadata.batch-apply-refusals-reset forgets the structural refusals that
// metadata.batch-apply-cached remembers (batch_apply_refusal.go), so the next
// batch evaluates those books again.

package server

import (
	"context"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// resetApplyRefusals counts, and unless dryRun deletes, the refusal records of
// bookIDs (all of them when empty). It returns how many records matched.
func resetApplyRefusals(ctx context.Context, kv database.RawKVStore, bookIDs []string, dryRun bool) (int, error) {
	return resetApplyRefusalsVia(ctx, kv, kv, bookIDs, dryRun)
}
