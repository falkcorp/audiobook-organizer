// file: internal/plugins/dedup/kinds_embedding_head_test.go
// version: 1.0.0
// guid: 7054ea0d-62ea-4572-ac14-5317559dfa29
// last-edited: 2026-12-07

package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// headEmbeddingReads is HEAD's reads for the embedding cores: the embedding
// store and the main store the HEAD bodies read through p.embeddingStore and
// p.store.
type headEmbeddingReads struct {
	emb   *database.EmbeddingStore
	books pluginBookReader
}

func (h headEmbeddingReads) ListByType(entityType string) ([]database.Embedding, error) {
	return h.emb.ListByType(entityType)
}

func (h headEmbeddingReads) Get(entityType, entityID string) (*database.Embedding, error) {
	return h.emb.Get(entityType, entityID)
}

func (h headEmbeddingReads) ListLabeledExamples(f database.LabeledExampleFilter) ([]database.LabeledExample, error) {
	return h.emb.ListLabeledExamples(f)
}

func (h headEmbeddingReads) ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	return h.emb.ListCandidates(f)
}

func (h headEmbeddingReads) GetBookByID(id string) (*database.Book, error) {
	return h.books.GetBookByID(id)
}

func (h headEmbeddingReads) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return h.books.GetBookFiles(bookID)
}

func (h headEmbeddingReads) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return h.books.GetAllBooksCore(limit, offset)
}

func (h headEmbeddingReads) GetAllAuthors() ([]database.Author, error) {
	return h.books.GetAllAuthors()
}

// headEmbeddingWriter is HEAD's writes for the embedding cores: each method
// calls exactly what the HEAD body called (rule R10 item 5).
type headEmbeddingWriter struct{ emb *database.EmbeddingStore }

func (h headEmbeddingWriter) Delete(entityType, entityID string) error {
	return h.emb.Delete(entityType, entityID)
}

func (h headEmbeddingWriter) UpsertLabeledExample(ex database.LabeledExample) error {
	return h.emb.UpsertLabeledExample(ex)
}

func (h headEmbeddingWriter) ReclassifyCandidate(id int64, fromStatus, toStatus string) error {
	return h.emb.ReclassifyCandidate(id, fromStatus, toStatus)
}

func (h headEmbeddingWriter) UpdateCandidateScores(updates []database.CandidateScoreUpdate) (int, []int64, error) {
	return h.emb.UpdateCandidateScores(updates)
}

func (h headEmbeddingWriter) SyncCandidateWrites() error { return h.emb.SyncCandidateWrites() }
