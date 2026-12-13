// file: internal/books/aitypes/types.go
// guid: ffcb3052-84b5-46b0-aded-73bc2648af4c

package aitypes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/covertext"
)

// DedupEntity describes one side of a duplicate-pair candidate for LLM review.
// Fields are optional — empty strings are elided from the prompt.
type DedupEntity struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	Author   string `json:"author,omitempty"`
	Narrator string `json:"narrator,omitempty"`
	Series   string `json:"series,omitempty"`
	ISBN     string `json:"isbn,omitempty"`
	ASIN     string `json:"asin,omitempty"`
	// For author entities, Title holds the author name and other fields are empty.
}

// DedupPairInput is one pair (A, B) the caller wants the LLM to adjudicate.
// The caller assigns Index so responses can be matched back.
type DedupPairInput struct {
	Index      int         `json:"index"`
	EntityType string      `json:"entity_type"` // "book" or "author"
	A          DedupEntity `json:"a"`
	B          DedupEntity `json:"b"`
	Similarity float64     `json:"similarity"`
}

// DedupPairVerdict is the LLM's judgment for a single pair.
type DedupPairVerdict struct {
	Index       int    `json:"index"`
	IsDuplicate bool   `json:"is_duplicate"`
	Confidence  string `json:"confidence"` // "high" | "medium" | "low"
	Reason      string `json:"reason"`
}

// ApplyVerdictsResult is what one ApplyVerdicts call did.
type ApplyVerdictsResult struct {
	// Applied counts verdicts written to a pending candidate.
	Applied int
	// SkippedStale counts verdicts for candidates no longer pending (the owner
	// dismissed it, it was merged, or an earlier apply of this same batch
	// already resolved it). Nothing is written for these and nothing is merged.
	SkippedStale int
	// Advised counts verdicts on a pinned (manual) candidate, recorded as
	// advice for the human reviewer only. They change no status, band, score
	// or layer and never merge.
	Advised int
}

// MetadataCandidateScorer ranks candidate metadata search results by how well
// each one matches a query book. It is the abstraction point that lets the
// metadata fetch pipeline swap between embedding cosine similarity, a chat
// LLM judgment, a cross-encoder reranker, or a simple token-overlap fallback
// without the caller knowing which implementation is in use.
//
// Contract for all implementations:
//
//   - Score must return exactly one score per input candidate, in the same
//     order as the input slice.
//   - Scores must be clamped to [0.0, 1.0] where 1.0 means "definitely the
//     same book" and 0.0 means "definitely not."
//   - Implementations must NEVER return a partial result with a nil error.
//     Any failure (API error, missing dependency, empty query) returns
//     (nil, err) so the caller can fall back to the next tier.
//   - An empty cands slice returns (nil, nil) — not an error, just nothing
//     to score.
//   - Name returns a short identifier used in logs and UI badges
//     ("embedding", "llm:gpt-5-mini", "rerank:cohere-v3"). It must be stable
//     across the lifetime of a process so logs stay searchable.
type MetadataCandidateScorer interface {
	Score(ctx context.Context, q Query, cands []Candidate) ([]float64, error)
	Name() string
}

// Query describes the book the caller is searching metadata for. BookID is
// an optional fast-path — if set and the scorer has a pre-computed vector
// for that book in the EmbeddingStore, it can skip the cost of re-embedding
// the query. Scorers that do not have an embedding store should just ignore
// BookID.
type Query struct {
	BookID   string
	Title    string
	Author   string
	Narrator string
}

// Candidate is one search result being scored. Fields mirror the identity
// slice of metadata.BookMetadata — title, author, narrator — because those
// are the three fields that matter for ranking and including more (publisher,
// description, cover URL) just inflates token counts without improving the
// signal.
type Candidate struct {
	Title    string
	Author   string
	Narrator string
}

// MetadataLLMQuery describes the book the caller is searching metadata for.
// It's the AI-package-local view of ai.Query, kept separate so the JSON
// field names used in the LLM prompt are frozen regardless of future changes
// to the public scorer interface.
type MetadataLLMQuery struct {
	Title    string `json:"title"`
	Author   string `json:"author,omitempty"`
	Narrator string `json:"narrator,omitempty"`
}

// MetadataLLMCandidate is one search result the LLM ranks against the query.
type MetadataLLMCandidate struct {
	Index    int    `json:"index"`
	Title    string `json:"title"`
	Author   string `json:"author,omitempty"`
	Narrator string `json:"narrator,omitempty"`
}

// MetadataLLMScore is the LLM's judgment for a single candidate. Score is
// in [0.0, 1.0] where 1.0 means "definitely the same book." Reason is a
// short one-sentence explanation suitable for display in a debug log or UI
// tooltip.
type MetadataLLMScore struct {
	Index  int     `json:"index"`
	Score  float64 `json:"score"`
	Reason string  `json:"reason"`
}

// EmbeddingCache is the content-hash cache an embedder consults before it
// calls out; *database.EmbeddingStore implements it.
//
// Get returns (nil, nil) on a cache miss so callers can use the
// two-valued result without needing a sentinel error constant.
// Put is called with the newly-embedded vectors after a successful
// API call; a Put failure is logged but never fatal because the
// cache is an optimization, not a correctness requirement.
//
// Added after the 2026-04-11 OpenAI quota incident: the metadata
// scorer was re-embedding every candidate on every fetch — no
// content-hash cache existed — and burned the entire monthly
// budget in minutes.
type EmbeddingCache interface {
	GetCachedEmbedding(textHash, model string) ([]float32, error)
	PutCachedEmbedding(textHash, model string, vector []float32) error
}

// BuildEmbeddingText constructs a human-readable text representation of an entity
// suitable for embedding. entityType may be "book" or "author".
//
// Prefer BuildBookEmbeddingText for books — it adds series + sequence so two
// volumes of the same series ("Foo, Book 3" vs "Foo, Book 4") produce vectors
// that actually differ. Without that, near-identical titles collapse into a
// dense cluster of false ~100% cosine matches.
func BuildEmbeddingText(entityType, title, author, narrator string) string {
	switch entityType {
	case "book":
		if narrator != "" {
			return fmt.Sprintf("%s by %s narrated by %s", title, author, narrator)
		}
		return fmt.Sprintf("%s by %s", title, author)
	case "author":
		return title
	default:
		return title
	}
}

// BuildBookEmbeddingText is the book-specific variant that incorporates series
// and sequence. Use this whenever the caller has a Book record. Including the
// series name and number in the embedding text materially separates volumes of
// a series in vector space — without it, "Reclaiming Honor by John Smith" and
// the same string for book 7 produce identical embeddings and the dedup
// engine reports a spurious 100% match across the whole series.
//
// Callers that don't have series info (e.g. external metadata candidates that
// haven't been resolved yet) should pass empty strings; the output then
// matches BuildEmbeddingText("book", ...).
func BuildBookEmbeddingText(title, author, narrator, seriesName, seriesSequence string) string {
	base := BuildEmbeddingText("book", title, author, narrator)
	switch {
	case seriesName != "" && seriesSequence != "":
		return fmt.Sprintf("%s (%s #%s)", base, seriesName, seriesSequence)
	case seriesName != "":
		return fmt.Sprintf("%s (%s)", base, seriesName)
	case seriesSequence != "":
		return fmt.Sprintf("%s (#%s)", base, seriesSequence)
	default:
		return base
	}
}

// TextHash returns the SHA-256 hex digest of the input string (64 characters).
func TextHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

// CoverTextResult is one successful read.
type CoverTextResult struct {
	Text       *covertext.Text
	Raw        string
	Model      string
	EndpointID string
}

// EmbedBatchItem is one book→text pair submitted for async embedding.
type EmbedBatchItem struct {
	BookID string
	Text   string
}

// BatchRawResult holds one row of a finished batch as text: the reply, or the
// row's error. The diagnostics analysis stores its rows in this shape (its
// "raw_responses"), which the diagnostics routes read back.
type BatchRawResult struct {
	CustomID string `json:"custom_id"`
	Content  string `json:"content"`
	Error    string `json:"error,omitempty"`
}
