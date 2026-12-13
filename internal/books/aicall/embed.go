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
func (l *Layer) Embedder(model string, cache aitypes.EmbeddingCache) *Embedder {
	return &Embedder{l: l, model: model, cache: cache}
}

// Model is the pinned embedding model.
func (e *Embedder) Model() string { return e.model }

// EmbedBatch returns one vector per text, in order. Cache hits cost nothing;
// the misses go to the router in one request.
func (e *Embedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, len(texts))
	var missAt []int
	var miss []string
	for i, t := range texts {
		if e.cache != nil {
			vec, err := e.cache.GetCachedEmbedding(aitypes.TextHash(t), e.model)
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
	resp, err := e.l.r.Embed(ctx, e.l.caps.EmbedText, ai.EmbedRequest{Inputs: miss}, ai.WithPinnedModel(e.model))
	if err != nil {
		return nil, err
	}
	if len(resp.Vectors) != len(miss) {
		return nil, fmt.Errorf("embedding API returned %d results for %d inputs", len(resp.Vectors), len(miss))
	}
	for j, vec := range resp.Vectors {
		out[missAt[j]] = vec
		if e.cache != nil {
			if err := e.cache.PutCachedEmbedding(aitypes.TextHash(miss[j]), e.model, vec); err != nil {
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
