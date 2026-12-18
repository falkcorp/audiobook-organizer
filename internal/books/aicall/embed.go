// file: internal/books/aicall/embed.go
// guid: 80e90c5f-dc00-440a-874c-a244a7021776

package aicall

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// Embedder embeds text through books.embed_text with one pinned model. The
// router fails over only to endpoints serving that same model, because vectors
// from different models are not comparable (and HEAD's EmbeddingClient is
// pinned to one model for the same reason).
type Embedder struct {
	l     *Layer
	model string
	cache aitypes.EmbeddingCache
}

var _ TextEmbedder = (*Embedder)(nil)

// Embedder is the embedder for model. cache, when non-nil, is consulted per
// text hash before the router is asked and written after (HEAD's
// EmbeddingClient.WithCache); a cache error is logged and treated as a miss.
//
// An empty model pins, at each call, the model of the endpoint the router
// would try first for books.embed_text (EmbedModel): the operator's endpoint
// settings, which the cutover carried from HEAD's embedding model, decide it,
// and a stored vector of another model reads as stale.
func (l *Layer) Embedder(model string, cache aitypes.EmbeddingCache) *Embedder {
	return &Embedder{l: l, model: model, cache: cache}
}

// EmbedModel is the model the router's first candidate for books.embed_text
// embeds with, "" when no endpoint serves it.
func (l *Layer) EmbedModel() string {
	if l == nil {
		return ""
	}
	cands, _, err := l.r.Candidates(l.caps.EmbedText)
	if err != nil || len(cands) == 0 {
		return ""
	}
	return cands[0].Model
}

// Model is the pinned embedding model: the one given, else EmbedModel now.
func (e *Embedder) Model() string {
	if e.model != "" {
		return e.model
	}
	return e.l.EmbedModel()
}

// EmbedBatch returns one vector per text, in order. Cache hits cost nothing;
// the misses go to the router in one request.
func (e *Embedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	model := e.Model()
	if model == "" {
		return nil, fmt.Errorf("%w: no endpoint serves %s", ai.ErrNoCapableEndpoint, e.l.caps.EmbedText.ID())
	}
	out := make([][]float32, len(texts))
	var missAt []int
	var miss []string
	for i, t := range texts {
		if e.cache != nil {
			vec, err := e.cache.GetCachedEmbedding(aitypes.TextHash(t), model)
			if err != nil {
				embedLog.Warn("embedding cache get failed: %v", err)
			}
			if err == nil && vec != nil {
				out[i] = vec
				continue
			}
		}
		missAt = append(missAt, i)
		miss = append(miss, t)
	}
	if len(miss) == 0 {
		return out, nil
	}
	resp, err := e.l.r.Embed(ctx, e.l.caps.EmbedText, ai.EmbedRequest{Inputs: miss, User: userEmbeddings}, ai.WithPinnedModel(model))
	if err != nil {
		return nil, err
	}
	if len(resp.Vectors) != len(miss) {
		return nil, fmt.Errorf("embedding API returned %d results for %d inputs", len(resp.Vectors), len(miss))
	}
	for j, vec := range resp.Vectors {
		out[missAt[j]] = vec
		if e.cache != nil {
			if err := e.cache.PutCachedEmbedding(aitypes.TextHash(miss[j]), model, vec); err != nil {
				embedLog.Warn("embedding cache put failed: %v", err)
			}
		}
	}
	return out, nil
}

// EmbedOne embeds one text through EmbedBatch (and so through the cache).
func (e *Embedder) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("no embedding returned")
	}
	return vecs[0], nil
}

// embedLog carries the embedder's cache warnings through books' logger.
var embedLog = logger.New("aicall")

// Capacity is how many embed requests can be in flight at once across the
// endpoints serving the pinned model right now (0 when none can): a fan-out
// sizes its worker pool from it.
func (e *Embedder) Capacity() int {
	model := e.Model()
	if model == "" {
		return 0
	}
	return e.l.r.Capacity(e.l.caps.EmbedText, ai.WithPinnedModel(model))
}

// Readiness is nil when an embed fan-out can start: some endpoint serves the
// pinned model now. Otherwise it is the router's refusal, naming each endpoint
// and why (errors.Is ai.ErrNoCapableEndpoint), so an op fails once at start
// instead of once per book.
func (e *Embedder) Readiness() error {
	model := e.Model()
	var opts []ai.CallOption
	if model != "" {
		opts = append(opts, ai.WithPinnedModel(model))
	}
	cands, refusals, err := e.l.r.Candidates(e.l.caps.EmbedText, opts...)
	if err != nil {
		return err
	}
	if len(cands) == 0 || model == "" {
		return &ai.NoCapableEndpointError{Capability: e.l.caps.EmbedText.ID(), Refusals: refusals}
	}
	return nil
}

// SubmitBatch submits items for async embedding on the pinned model
// (Layer.SubmitEmbedBatch) and returns the job ID.
func (e *Embedder) SubmitBatch(ctx context.Context, items []aitypes.EmbedBatchItem) (string, error) {
	return e.l.SubmitEmbedBatch(ctx, e.Model(), items)
}
