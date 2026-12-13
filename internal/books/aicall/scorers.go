// file: internal/books/aicall/scorers.go
// guid: 1c449d52-88d6-4b22-9eae-e43756984c87

package aicall

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// EmbeddingScorer ranks metadata candidates by cosine similarity between the
// query book's embedding and each candidate's embedding. When a BookID is
// supplied and the EmbeddingStore has a cached vector for that book, the
// query embedding step is skipped entirely — this is the common case in
// production since all library books are embedded by the initial backfill.
type EmbeddingScorer struct {
	api   TextEmbedder
	store *database.EmbeddingStore // optional; enables BookID fast-path
}

// NewEmbeddingScorer scores with client (books' Embedder in production).
// A nil store is allowed and disables the BookID fast-path — the scorer
// will always embed the query text on the fly.
func NewEmbeddingScorer(client TextEmbedder, store *database.EmbeddingStore) *EmbeddingScorer {
	return &EmbeddingScorer{api: client, store: store}
}

// Name implements aitypes.MetadataCandidateScorer.
func (s *EmbeddingScorer) Name() string { return "embedding" }

// Score implements aitypes.MetadataCandidateScorer.
func (s *EmbeddingScorer) Score(ctx context.Context, q aitypes.Query, cands []aitypes.Candidate) ([]float64, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	if s.api == nil {
		return nil, fmt.Errorf("embedding scorer: no embedding API configured")
	}

	qVec, err := s.queryVector(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("embedding scorer: query vector: %w", err)
	}

	texts := make([]string, len(cands))
	for i, c := range cands {
		texts[i] = aitypes.BuildEmbeddingText("book", c.Title, c.Author, c.Narrator)
	}

	candVecs, err := s.api.EmbedBatch(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("embedding scorer: candidate batch: %w", err)
	}
	if len(candVecs) != len(cands) {
		return nil, fmt.Errorf("embedding scorer: batch returned %d vectors for %d candidates",
			len(candVecs), len(cands))
	}

	scores := make([]float64, len(cands))
	for i, cv := range candVecs {
		cos := database.CosineSimilarity(qVec, cv)
		if cos < 0 {
			cos = 0
		}
		scores[i] = float64(cos)
	}
	return scores, nil
}

// queryVector returns the vector for the query book, preferring the
// EmbeddingStore fast-path when a BookID is set and a cached vector exists,
// and falling back to a live API embed otherwise.
func (s *EmbeddingScorer) queryVector(ctx context.Context, q aitypes.Query) ([]float32, error) {
	if q.BookID != "" && s.store != nil {
		if existing, err := s.store.Get("book", q.BookID); err == nil && existing != nil &&
			len(existing.Vector) > 0 && s.modelMatches(existing.Model) {
			return existing.Vector, nil
		}
	}
	text := aitypes.BuildEmbeddingText("book", q.Title, q.Author, q.Narrator)
	return s.api.EmbedOne(ctx, text)
}

// modelMatches reports whether a stored embedding's model matches the
// scorer's live API model. A mismatch — e.g. after switching the embedding
// backend from OpenAI (text-embedding-3-large, 3072-dim) to a local model
// (bge-m3, 1024-dim) — must force a live re-embed even though a cached
// vector exists; otherwise CosineSimilarity silently returns 0 against the
// mismatched vector. Empty stored model (pre-model-tagging rows) counts as
// a mismatch so those are re-embedded too. Mirrors
// internal/dedup/engine.go's embeddingModelMatches.
func (s *EmbeddingScorer) modelMatches(storedModel string) bool {
	if storedModel == "" {
		return false
	}
	return storedModel == s.api.Model()
}

// LLMScorer satisfies aitypes.MetadataCandidateScorer by delegating to
// MetadataReranker.ScoreMetadataCandidates. It's the third tier in the
// metadata candidate scoring stack: F1 (free) → embedding (cheap) →
// LLM (slower, more accurate, opt-in per search).
type LLMScorer struct {
	backend MetadataReranker
}

// NewLLMScorer scores with reranker (books' Layer in production). A nil
// reranker yields a scorer whose Score method always returns an error,
// which falls through to the next tier in scoreBaseCandidates.
func NewLLMScorer(reranker MetadataReranker) *LLMScorer {
	return &LLMScorer{backend: reranker}
}

// Name implements aitypes.MetadataCandidateScorer.
func (s *LLMScorer) Name() string { return "llm" }

// Score implements aitypes.MetadataCandidateScorer.
func (s *LLMScorer) Score(ctx context.Context, q aitypes.Query, cands []aitypes.Candidate) ([]float64, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	if s.backend == nil {
		return nil, fmt.Errorf("llm scorer: no backend configured")
	}

	query := aitypes.MetadataLLMQuery{
		Title:    q.Title,
		Author:   q.Author,
		Narrator: q.Narrator,
	}
	llmCands := make([]aitypes.MetadataLLMCandidate, len(cands))
	for i, c := range cands {
		llmCands[i] = aitypes.MetadataLLMCandidate{
			Index:    i,
			Title:    c.Title,
			Author:   c.Author,
			Narrator: c.Narrator,
		}
	}

	raw, err := s.backend.ScoreMetadataCandidates(ctx, query, llmCands)
	if err != nil {
		return nil, fmt.Errorf("llm scorer: %w", err)
	}

	// Rehydrate scores into input order. Missing indices default to 0.0
	// (the caller should treat those as "use the base score instead").
	scores := make([]float64, len(cands))
	for _, r := range raw {
		if r.Index < 0 || r.Index >= len(scores) {
			continue
		}
		score := r.Score
		if score < 0 {
			score = 0
		}
		if score > 1 {
			score = 1
		}
		scores[r.Index] = score
	}
	return scores, nil
}

var (
	_ aitypes.MetadataCandidateScorer = (*EmbeddingScorer)(nil)
	_ aitypes.MetadataCandidateScorer = (*LLMScorer)(nil)
)
