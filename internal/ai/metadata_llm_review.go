// file: internal/ai/metadata_llm_review.go
// version: 3.5.1
// guid: e4f92b17-3c8a-4d65-a1f3-9b2e07d84c61
// last-edited: 2026-12-12

package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"
)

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

// metadataLLMBatchSize caps the number of candidates sent per chat request.
// Matches dedupReviewBatchSize in dedup_review.go — 25 is comfortably under
// the structured-JSON token limits with typical per-candidate payloads.
const metadataLLMBatchSize = aiprompts.MetadataRerankChunk

// ScoreMetadataCandidates asks the chat LLM to rank candidate metadata search
// results against a query book. It batches inputs internally and returns one
// score per candidate, in input order. Indices in the response are used to
// route scores back to their input slot — missing indices default to 0.0
// (the caller should treat them as "LLM didn't rank this one, use the base
// score instead").
//
// Returns (nil, err) on any failure so callers can fall back to the base
// scorer — no partial results with a nil error.
func (p *OpenAIParser) ScoreMetadataCandidates(
	ctx context.Context,
	query MetadataLLMQuery,
	candidates []MetadataLLMCandidate,
) ([]MetadataLLMScore, error) {
	if !p.enabled {
		return nil, fmt.Errorf("OpenAI parser is not enabled")
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	// Ensure every candidate carries a sequential index so the LLM can
	// reference them unambiguously. We don't trust the caller to pre-number.
	indexed := make([]MetadataLLMCandidate, len(candidates))
	for i, c := range candidates {
		c.Index = i
		indexed[i] = c
	}

	var all []MetadataLLMScore
	for start := 0; start < len(indexed); start += metadataLLMBatchSize {
		end := min(start+metadataLLMBatchSize, len(indexed))
		batch := indexed[start:end]
		scores, err := p.scoreMetadataBatch(ctx, query, batch)
		if err != nil {
			return all, fmt.Errorf("metadata LLM batch [%d:%d]: %w", start, end, err)
		}
		all = append(all, scores...)
	}
	return all, nil
}

// PRIORITY: Interactive
// scoreMetadataBatch sends a synchronous chat-completion request ranking
// candidate metadata. Called during user-initiated metadata search where
// the UI is awaiting the ranked response; latency is the primary concern,
// so this MUST stay on the sync endpoint. Bulk callers (if any are ever
// added) should use a separate SubmitMetadataReviewJob built via aijobs.
func (p *OpenAIParser) scoreMetadataBatch(
	ctx context.Context,
	query MetadataLLMQuery,
	batch []MetadataLLMCandidate,
) ([]MetadataLLMScore, error) {
	systemPrompt := aiprompts.MetadataRerankSystem

	payload := struct {
		Query      MetadataLLMQuery       `json:"query"`
		Candidates []MetadataLLMCandidate `json:"candidates"`
	}{
		Query:      query,
		Candidates: batch,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	userPrompt := aiprompts.MetadataRerankUser(payloadJSON)

	jsonObjectFormat := shared.NewResponseFormatJSONObjectParam()

	var scores []MetadataLLMScore
	if err := DoWithRetry(ctx, p.maxRetries+1, 2*time.Second, func() error {
		meta := p.callMeta(TaskMetadataReview, p.metadataReviewModel())
		completion, err := observe(ctx, meta, func(callCtx context.Context) (*openai.ChatCompletion, error) {
			return p.client.Chat.Completions.New(callCtx, openai.ChatCompletionNewParams{
				Messages: []openai.ChatCompletionMessageParamUnion{
					openai.SystemMessage(systemPrompt),
					openai.UserMessage(userPrompt),
				},
				Model:                shared.ChatModel(p.metadataReviewModel()), // metadata LLM review uses MetadataReviewModel
				MaxCompletionTokens:  param.NewOpt[int64](aiprompts.MetadataRerankMaxTokens),
				PromptCacheKey:       param.NewOpt("audiobook-metadata-score-v1"),
				PromptCacheRetention: openai.ChatCompletionNewParamsPromptCacheRetention24h,
				ResponseFormat: openai.ChatCompletionNewParamsResponseFormatUnion{
					OfJSONObject: &jsonObjectFormat,
				},
				User: openai.String("ao-metadata-review"),
			})
		}, chatUsage)
		if err != nil {
			return fmt.Errorf("OpenAI API call failed: %w", err)
		}
		if len(completion.Choices) == 0 {
			return noChoicesReply(ctx, meta)
		}
		var result struct {
			Scores []MetadataLLMScore `json:"scores"`
		}
		if err := json.Unmarshal([]byte(completion.Choices[0].Message.Content), &result); err != nil {
			// The request was ok (observe counted it); the reply was not usable.
			rerr := newReplyParseError(err, completion.Choices[0].Message.Content)
			recordReplyFailure(ctx, meta, rerr)
			return rerr
		}
		scores = result.Scores
		return nil
	}); err != nil {
		return nil, err
	}
	return scores, nil
}
