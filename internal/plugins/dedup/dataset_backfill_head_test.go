// file: internal/plugins/dedup/dataset_backfill_head_test.go
// version: 1.0.0
// guid: ebad2a02-c0b8-4aed-831e-681004c5b653
// last-edited: 2026-12-07

// Package dedup — op dedup.dataset-backfill (spec C4 backfill).
//
// Iterates all pending candidates, builds a LabeledExample for each, runs the
// deterministic catchers (Classify), and writes the labeled example to the
// dedup:label keyspace. With apply=true, any candidate a catcher labels
// "not_dup" is suppressed (status → "dismissed") so residual part-vs-whole /
// missing-file false positives leave the review queue.
//
// Dry-run by default: reports counts, writes nothing. The apply path is
// idempotent — UpsertLabeledExample overwrites and re-dismissing an already-
// dismissed candidate is a no-op, so re-running is safe (no done-flag needed).
//
// NOTE on suppression counts: in practice, the dominant residual class (stub /
// unscanned-file pairs with one side duration=0) is NOT caught by the
// duration-ratio or missing-file catchers when file records exist but the file
// is 0-second. The op labels and suppresses only what the catchers actually
// fire on — counters are always honest and may be lower than the total pending
// backlog. That is by design.
package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// datasetBackfillParams are the JSON parameters accepted by the op.
type datasetBackfillParams struct {
	// Apply, if true, writes labeled examples and suppresses not_dup candidates.
	// Default false (dry-run) — the op only reports counts, writes nothing.
	Apply bool `json:"apply"`
}

// datasetBackfillEmbeddingStore is the narrow embedding-store surface
// runDatasetBackfill needs: list pending candidates, upsert a labeled
// example, and (apply=true) flip a candidate's status. Abstracted so the
// apply-path's upsert-failure handling can be unit-tested with a fake that
// simulates a write failure (the real *database.EmbeddingStore satisfies
// this interface unmodified). Mirrors labeledExampleStore in
// rescore_labeled_examples.go.
type datasetBackfillEmbeddingStore interface {
	ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error)
	UpsertLabeledExample(ex database.LabeledExample) error
	// ReclassifyCandidate is the guarded automated status write: it re-checks
	// the row under the manual-pin lock (see its doc).
	ReclassifyCandidate(id int64, fromStatus, toStatus string) error
}

// headDatasetReads is HEAD's reads for the core: the embedding store's candidate
// listing and the main store's book lookups.
type headDatasetReads struct {
	emb   datasetBackfillCandidateLister
	books interface {
		GetBookByID(id string) (*database.Book, error)
		GetBookFiles(bookID string) ([]database.BookFile, error)
	}
}

// datasetBackfillCandidateLister is the listing half of
// datasetBackfillEmbeddingStore.
type datasetBackfillCandidateLister interface {
	ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error)
}

func (h headDatasetReads) ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	return h.emb.ListCandidates(f)
}
func (h headDatasetReads) GetBookByID(id string) (*database.Book, error) {
	return h.books.GetBookByID(id)
}
func (h headDatasetReads) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return h.books.GetBookFiles(bookID)
}
