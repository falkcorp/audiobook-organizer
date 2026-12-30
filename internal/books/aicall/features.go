// file: internal/books/aicall/features.go
// guid: fae6b52d-41cc-4a1c-bc7c-600eec46630d

package aicall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// errEmptyReply is a reply that came back with no text: the endpoint answered
// and said nothing (HEAD's "no choices").
var errEmptyReply = errors.New("the endpoint returned an empty reply")

// jsonRequest is one JSON-object text request: HEAD asks every books feature in
// json mode (response_format json_object), whatever the endpoint declares.
func jsonRequest(system string, user []ai.Part, maxTokens int) ai.TextRequest {
	return ai.TextRequest{
		System:          system,
		Messages:        []ai.Message{{Role: ai.RoleUser, Parts: user}},
		Output:          ai.OutputFormat{Kind: ai.OutputJSONObject},
		MaxOutputTokens: maxTokens,
	}
}

// The prompt cache keys and user tags HEAD's internal/ai sent with each
// synchronous request (F7-09 ruling R28), sent again through core's
// TextRequest. The keys are versioned with their prompts: change a prompt's
// prefix, bump its key. HEAD's Batch API lines carried neither, and the books
// batches do not either.
const (
	cacheKeyFilenameParse   = "audiobook-filename-parser-v1"
	cacheKeyAudiobookParse  = "audiobook-context-parser-v1"
	cacheKeyBatchParse      = "audiobook-batch-parser-v1"
	cacheKeyCoverArt        = "audiobook-cover-parser-v1"
	cacheKeyAuthorReview    = "audiobook-author-dedup-v4"
	cacheKeyAuthorDiscovery = "audiobook-author-discover-v4"
	cacheKeyMetadataRerank  = "audiobook-metadata-score-v1"

	userMetadata       = "ao-metadata"
	userMetadataReview = "ao-metadata-review"
	userEmbeddings     = "ao-embeddings"
)

// tagged is req with HEAD's prompt cache key and user tag for its feature.
func tagged(req ai.TextRequest, cacheKey, user string) ai.TextRequest {
	req.PromptCacheKey, req.User = cacheKey, user
	return req
}

// text is a user turn of one text part.
func text(s string) []ai.Part { return []ai.Part{{Text: s}} }

// generate runs req on c and returns the reply text; an empty reply is a
// *aitypes.ReplyParseError, as HEAD's empty-choices reply is.
func (l *Layer) generate(ctx context.Context, c ai.Capability, req ai.TextRequest, opts ...ai.CallOption) (string, error) {
	resp, err := l.r.Generate(ctx, c, req, opts...)
	if err != nil {
		return "", err
	}
	if resp.Text == "" {
		return "", aitypes.NewReplyParseError(errEmptyReply, "")
	}
	return resp.Text, nil
}

// cacheKey is the parse cache's key for one input of one feature.
func cacheKey(prefix, input string) string {
	h := sha256.Sum256([]byte(prefix + ":" + input))
	return hex.EncodeToString(h[:16])
}

// cached runs parse through the parse cache under key.
func (l *Layer) cached(key string, parse func() (*aitypes.ParsedMetadata, error)) (*aitypes.ParsedMetadata, error) {
	if l.opts.Cache != nil {
		if m, ok := l.opts.Cache.Get(key); ok {
			return m, nil
		}
	}
	m, err := parse()
	if err == nil && l.opts.Cache != nil {
		l.opts.Cache.Set(key, m)
	}
	return m, err
}

// ParseFilename parses one filename (books.filename_parse).
func (l *Layer) ParseFilename(ctx context.Context, filename string) (*aitypes.ParsedMetadata, error) {
	return l.cached(cacheKey("filename", filename), func() (*aitypes.ParsedMetadata, error) {
		reply, err := l.generate(ctx, l.caps.FilenameParse, tagged(jsonRequest(aiprompts.FilenameParseSystem,
			text(aiprompts.FilenameParseUser(filename)), aiprompts.FilenameParseMaxTokens), cacheKeyFilenameParse, userMetadata))
		if err != nil {
			return nil, err
		}
		return aitypes.DecodeParsedMetadata(filename, reply)
	})
}

// ParseAudiobook parses one book from its path and known metadata
// (books.audiobook_parse).
func (l *Layer) ParseAudiobook(ctx context.Context, abCtx aitypes.AudiobookContext) (*aitypes.ParsedMetadata, error) {
	return l.cached(cacheKey("audiobook", abCtx.FilePath), func() (*aitypes.ParsedMetadata, error) {
		reply, err := l.generate(ctx, l.caps.AudiobookParse, tagged(jsonRequest(aiprompts.AudiobookParseSystem,
			text(aiprompts.AudiobookParseUser(abCtx.Facts())), aiprompts.AudiobookParseMaxTokens), cacheKeyAudiobookParse, userMetadata))
		if err != nil {
			return nil, err
		}
		return aitypes.DecodeParsedMetadata(abCtx.FilePath, reply)
	})
}

// ParseBatch parses several filenames in one request (books.filename_parse):
// exactly len(filenames) results matched by position, or an error. More
// filenames than config.AIParseBatchSizeCeiling is an error, never a
// truncation (HEAD's rule).
func (l *Layer) ParseBatch(ctx context.Context, filenames []string) ([]*aitypes.ParsedMetadata, error) {
	if len(filenames) == 0 {
		return []*aitypes.ParsedMetadata{}, nil
	}
	if len(filenames) > config.AIParseBatchSizeCeiling {
		return nil, fmt.Errorf("ParseBatch: %d filenames exceeds the %d-filename ceiling; lower ai_backend.parse_batch_size",
			len(filenames), config.AIParseBatchSizeCeiling)
	}
	var opts []ai.CallOption
	if l.opts.BatchTimeout != nil {
		// One endpoint's share. The caller's deadline ends the whole call
		// without failover, so an endpoint that hangs must run out first.
		opts = append(opts, ai.WithAttemptTimeout(l.opts.BatchTimeout()))
	}
	reply, err := l.generate(ctx, l.caps.FilenameParse, tagged(jsonRequest(aiprompts.BatchParseSystem,
		text(aiprompts.BatchParseUser(filenames)), aiprompts.BatchParseMaxTokens), cacheKeyBatchParse, userMetadata), opts...)
	if err != nil {
		return nil, err
	}
	return aitypes.DecodeParsedBatch(filenames, reply)
}

// ParseCoverArt reads metadata off a cover image (books.cover_art_vision,
// which requires a vision endpoint).
func (l *Layer) ParseCoverArt(ctx context.Context, imageBytes []byte, mimeType string) (*aitypes.ParsedMetadata, error) {
	if len(imageBytes) == 0 {
		return nil, fmt.Errorf("empty image data")
	}
	parts := []ai.Part{{Image: &ai.Image{MIME: mimeType, Data: imageBytes}}, {Text: aiprompts.CoverArtUserText}}
	reply, err := l.generate(ctx, l.caps.CoverArtVision, tagged(jsonRequest(aiprompts.CoverArtSystem, parts, aiprompts.CoverArtMaxTokens), cacheKeyCoverArt, userMetadata))
	if err != nil {
		return nil, err
	}
	return aitypes.DecodeParsedMetadata("(cover art)", reply)
}

// decodeInto decodes reply into v; a reply that does not decode is a
// *aitypes.ReplyParseError.
func decodeInto(reply string, v any) error {
	if err := json.Unmarshal([]byte(reply), v); err != nil {
		return aitypes.NewReplyParseError(err, reply)
	}
	return nil
}

// ReviewAuthorDuplicates reviews candidate duplicate-author groups
// (books.author_review).
func (l *Layer) ReviewAuthorDuplicates(ctx context.Context, groups []aitypes.AuthorDedupInput) ([]aitypes.AuthorDedupSuggestion, error) {
	if len(groups) == 0 {
		return []aitypes.AuthorDedupSuggestion{}, nil
	}
	raw, err := json.Marshal(groups)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal batch: %w", err)
	}
	reply, err := l.generate(ctx, l.caps.AuthorReview, tagged(jsonRequest(aiprompts.AuthorReviewSystem,
		text(aiprompts.AuthorReviewUser(raw)), aiprompts.AuthorReviewMaxTokens), cacheKeyAuthorReview, userMetadata))
	if err != nil {
		return nil, err
	}
	var out struct {
		Suggestions []aitypes.AuthorDedupSuggestion `json:"suggestions"`
	}
	if err := decodeInto(reply, &out); err != nil {
		return nil, err
	}
	return out.Suggestions, nil
}

// DiscoverAuthorDuplicates finds duplicate authors in one list
// (books.author_discovery).
func (l *Layer) DiscoverAuthorDuplicates(ctx context.Context, inputs []aitypes.AuthorDiscoveryInput) ([]aitypes.AuthorDiscoverySuggestion, error) {
	if len(inputs) == 0 {
		return []aitypes.AuthorDiscoverySuggestion{}, nil
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal batch: %w", err)
	}
	reply, err := l.generate(ctx, l.caps.AuthorDiscovery, tagged(jsonRequest(aiprompts.AuthorDiscoverySystem,
		text(aiprompts.AuthorDiscoveryUser(raw)), aiprompts.AuthorDiscoveryMaxTokens), cacheKeyAuthorDiscovery, userMetadata))
	if err != nil {
		return nil, err
	}
	var out struct {
		Suggestions []aitypes.AuthorDiscoverySuggestion `json:"suggestions"`
	}
	if err := decodeInto(reply, &out); err != nil {
		return nil, err
	}
	return out.Suggestions, nil
}

// ScoreMetadataCandidates ranks metadata search candidates against a query
// book (books.metadata_rerank), aiprompts.MetadataRerankChunk candidates per
// request. Every candidate is renumbered from 0 in input order first, as HEAD
// does. Any failure returns the scores so far with the error, so a caller falls
// back to its base scorer.
func (l *Layer) ScoreMetadataCandidates(ctx context.Context, query aitypes.MetadataLLMQuery, candidates []aitypes.MetadataLLMCandidate) ([]aitypes.MetadataLLMScore, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	indexed := make([]aitypes.MetadataLLMCandidate, len(candidates))
	for i, c := range candidates {
		c.Index = i
		indexed[i] = c
	}
	var all []aitypes.MetadataLLMScore
	for start := 0; start < len(indexed); start += aiprompts.MetadataRerankChunk {
		end := min(start+aiprompts.MetadataRerankChunk, len(indexed))
		scores, err := l.scoreChunk(ctx, query, indexed[start:end])
		if err != nil {
			return all, fmt.Errorf("metadata LLM batch [%d:%d]: %w", start, end, err)
		}
		all = append(all, scores...)
	}
	return all, nil
}

func (l *Layer) scoreChunk(ctx context.Context, query aitypes.MetadataLLMQuery, chunk []aitypes.MetadataLLMCandidate) ([]aitypes.MetadataLLMScore, error) {
	raw, err := json.Marshal(struct {
		Query      aitypes.MetadataLLMQuery       `json:"query"`
		Candidates []aitypes.MetadataLLMCandidate `json:"candidates"`
	}{query, chunk})
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	reply, err := l.generate(ctx, l.caps.MetadataRerank, tagged(jsonRequest(aiprompts.MetadataRerankSystem,
		text(aiprompts.MetadataRerankUser(raw)), aiprompts.MetadataRerankMaxTokens), cacheKeyMetadataRerank, userMetadataReview))
	if err != nil {
		return nil, err
	}
	var out struct {
		Scores []aitypes.MetadataLLMScore `json:"scores"`
	}
	if err := decodeInto(reply, &out); err != nil {
		return nil, err
	}
	return out.Scores, nil
}
