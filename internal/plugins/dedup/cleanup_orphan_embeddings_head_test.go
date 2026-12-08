// file: internal/plugins/dedup/cleanup_orphan_embeddings_head_test.go
// version: 1.0.0
// guid: 0810d925-02f3-4527-97b4-9c53b21ae4f6
// last-edited: 2026-12-07

// Package dedup — op dedup.cleanup-orphan-embeddings.
//
// PR #1802 fixed PebbleStore.DeleteBook to also delete a book's embedding row
// (emb:v:book:<id>) as part of the same batch that removes the book itself —
// but that fix is forward-only. It stops NEW orphans from being created; it
// does nothing about embeddings orphaned by book deletions that happened
// BEFORE the fix landed (merges/purges over the project's history). Those
// pre-existing orphans are the likely dominant cause of the
// `dedup.calibrate-embedding-thresholds` `skipped_dim=2841` figure (out of
// 5301 scored gold-label pairs) — the referenced book is gone, so nothing
// ever revisits or re-embeds the stale row to the current model/dimension.
//
// This op is the retroactive counterpart to #1802: it walks every
// `emb:v:book:*` row and, for each, checks whether GetBookByID still resolves
// the entity ID to a live book.
//
//   - Dry-run (default): reports orphaned vs. live counts and a bounded sample
//     of orphaned entity IDs + their stored .Model, for a reviewer to
//     spot-check before applying.
//   - Apply (apply=true): deletes ONLY the rows confirmed orphaned (GetBookByID
//     returned nil). A row whose book still exists is NEVER touched by this
//     op, regardless of that embedding's model/dimension — a live book's
//     stale-model embedding is in scope for dedup.embed-scan/reembed-embeddings,
//     not this cleanup op.
//
// Idempotent: apply only ever deletes rows it can currently prove orphaned, so
// a second apply run finds nothing left to delete.
package dedup

// cleanupOrphanEmbeddingsParams are the JSON parameters accepted by the op.
type cleanupOrphanEmbeddingsParams struct {
	// Apply, if true, deletes rows confirmed orphaned (book no longer exists).
	// Default false (dry-run/report only).
	Apply bool `json:"apply"`
}
