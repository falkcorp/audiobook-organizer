// file: internal/plugins/dedup/cleanup_orphan_author_embeddings_head_test.go
// version: 1.0.0
// guid: 136d3a54-04e4-4936-bce0-ce65aaaf25b7
// last-edited: 2026-12-07

// Package dedup — op dedup.cleanup-orphan-author-embeddings.
//
// Author-side counterpart to dedup.cleanup-orphan-embeddings (books, PR #1802
// follow-up). PR #1866's HydrateChromem model-mismatch guard stopped these
// rows from spamming a dimension-mismatch warning on every restart, but it
// only skips them — the dead rows stay in the embedding table forever. This
// op is the retroactive cleanup: it finds emb:v:author:* rows whose author ID
// no longer exists as a live author (merged into another author, or hard
// deleted) and reports/deletes them.
//
// # Why this can't reuse the book op's GetBookByID pattern
//
// The book op treats "GetBookByID returns nil" as the orphan signal. For
// authors that check is unsound: PebbleStore.GetAuthorByID follows a
// tombstone redirect for merged authors — GetAuthorByID(oldID) returns the
// CANONICAL author's data (non-nil), not nil, so a merged-away ID would look
// "live" and never get flagged. That silent redirect is exactly what let 3
// orphaned rows (authorIDs 39755, 40861, 42076) survive indefinitely: they
// were excluded from GetAllAuthors() (which iterates literal author:N Pebble
// keys, no tombstone-following) yet still had an embedding row, discovered
// while chasing a residual `dedup chromem upsert author` warning through
// PRs #1862/#1865/#1866.
//
// This op instead builds its "is this ID live" set directly from
// GetAllAuthors() — the same literal-key enumeration that HydrateChromem's
// author loop and the embedding backfill's author loop both rely on — so an
// ID is orphaned here if and only if it's exactly the condition that makes it
// unreachable by every other author-embedding code path in the system.
//
//   - Dry-run (default): reports orphaned vs. live counts and a bounded
//     sample of orphaned entity IDs + their stored .Model.
//   - Apply (apply=true): deletes ONLY the rows confirmed orphaned. A row
//     whose author still exists (by literal ID) is never touched, regardless
//     of that embedding's model/dimension — a live author's stale-model
//     embedding is in scope for a future author-side re-embed, not this op.
//
// Idempotent: apply only ever deletes rows it can currently prove orphaned,
// so a second apply run finds nothing left to delete.
package dedup

// cleanupOrphanAuthorEmbeddingsParams are the JSON parameters accepted by the op.
type cleanupOrphanAuthorEmbeddingsParams struct {
	// Apply, if true, deletes rows confirmed orphaned (author no longer
	// exists). Default false (dry-run/report only).
	Apply bool `json:"apply"`
}
