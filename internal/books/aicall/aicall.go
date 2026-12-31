// file: internal/books/aicall/aicall.go
// guid: 22d6554d-b997-43fa-a8d5-5def743e0d67

// Package aicall is books' AI layer over core's router (05-ai, F7-09): the
// feature methods internal/ai exposes to the scanner, dedup, metafetch, aiscan
// and the maintenance ops, implemented by capability ID on an ai.Router instead
// of on an OpenAI SDK client, plus the batch submits and the BatchHandlers that
// apply their results.
//
// It is DARK. Nothing in production constructs a Layer or registers its batch
// tasks; HEAD's internal/ai and internal/aidispatch stay the path in force. The
// interfaces below (MetadataParser, AuthorReviewer, MetadataReranker,
// TextEmbedder) are the method sets those callers use today, and HEAD's
// *ai.OpenAIParser and *ai.EmbeddingClient satisfy them (pinned by the tests),
// so the flip re-types each caller's field to the interface and then swaps the
// value it is given: from HEAD's client to a Layer.
//
// What changes at the swap, and what does not:
//   - The prompts, token limits, request chunking and reply decoding are HEAD's:
//     the prompts and limits come from internal/books/aiprompts, which HEAD
//     reads too, and the decoders are HEAD's own (aitypes.DecodeParsedMetadata
//     and friends).
//   - Endpoint choice, failover, cooldowns and concurrency are the router's.
//     HEAD's in-process retry loops (DoWithRetry, embedWithRetry) are not
//     carried: the router fails over to a peer and benches a failing endpoint,
//     and a second retry layer above it would multiply attempts.
//   - The model is the endpoint's (its text_model, embed_model or per-capability
//     override), not HEAD's config.AppConfig model fields.
package aicall

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicaps"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// MetadataParser is the metadata-parse surface (HEAD: *ai.OpenAIParser).
type MetadataParser interface {
	ParseFilename(ctx context.Context, filename string) (*aitypes.ParsedMetadata, error)
	ParseAudiobook(ctx context.Context, abCtx aitypes.AudiobookContext) (*aitypes.ParsedMetadata, error)
	ParseBatch(ctx context.Context, filenames []string) ([]*aitypes.ParsedMetadata, error)
	ParseCoverArt(ctx context.Context, imageBytes []byte, mimeType string) (*aitypes.ParsedMetadata, error)
}

// AuthorReviewer is the synchronous author dedup surface (HEAD: *ai.OpenAIParser).
type AuthorReviewer interface {
	ReviewAuthorDuplicates(ctx context.Context, groups []aitypes.AuthorDedupInput) ([]aitypes.AuthorDedupSuggestion, error)
	DiscoverAuthorDuplicates(ctx context.Context, inputs []aitypes.AuthorDiscoveryInput) ([]aitypes.AuthorDiscoverySuggestion, error)
}

// MetadataReranker is the metadata candidate rerank (HEAD: *ai.OpenAIParser,
// behind ai.LLMScorer).
type MetadataReranker interface {
	ScoreMetadataCandidates(ctx context.Context, query aitypes.MetadataLLMQuery, candidates []aitypes.MetadataLLMCandidate) ([]aitypes.MetadataLLMScore, error)
}

// TextEmbedder is the text embedding surface (HEAD: *ai.EmbeddingClient).
type TextEmbedder interface {
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
	EmbedOne(ctx context.Context, text string) ([]float32, error)
	Model() string
}

// Caps are books' capability handles on one router.
type Caps struct {
	FilenameParse    ai.Capability
	AudiobookParse   ai.Capability
	CoverArtVision   ai.Capability
	AuthorReview     ai.Capability
	AuthorDiscovery  ai.Capability
	MetadataRerank   ai.Capability
	DedupReview      ai.Capability
	AuthorDedupBatch ai.Capability
	EmbedText        ai.Capability
	EmbedTextBatch   ai.Capability
	Diagnostics      ai.Capability
	TranscribeBatch  ai.Capability
	TranscribeClip   ai.Capability
}

// fields maps a catalog ID to the handle it fills.
func (c *Caps) fields() map[string]*ai.Capability {
	return map[string]*ai.Capability{
		"books.filename_parse":        &c.FilenameParse,
		"books.audiobook_parse":       &c.AudiobookParse,
		"books.cover_art_vision":      &c.CoverArtVision,
		"books.author_review":         &c.AuthorReview,
		"books.author_discovery":      &c.AuthorDiscovery,
		"books.metadata_rerank":       &c.MetadataRerank,
		"books.dedup_review":          &c.DedupReview,
		"books.author_dedup_batch":    &c.AuthorDedupBatch,
		"books.embed_text":            &c.EmbedText,
		"books.embed_text_batch":      &c.EmbedTextBatch,
		"books.diagnostics":           &c.Diagnostics,
		"books.transcribe_batch":      &c.TranscribeBatch,
		"books.transcribe_intro_clip": &c.TranscribeClip,
	}
}

// Register registers books' 13 capabilities (aicaps.Specs) on r under module
// books, as Registrar.AICapability will at the flip, and returns the handles
// this layer calls. It must run before r.FreezeCatalog.
func Register(r *ai.Router) (Caps, error) {
	var c Caps
	f := c.fields()
	for _, s := range aicaps.Specs() {
		h, err := r.RegisterCapability(aicaps.Module, s)
		if err != nil {
			return Caps{}, fmt.Errorf("aicall: register %s: %w", s.ID, err)
		}
		if p, ok := f[s.ID]; ok {
			*p = h
		}
	}
	return c, nil
}

// Bind returns the handles of capabilities already registered on r (the
// flip's path, where the kernel's registrar did the registering).
func Bind(r *ai.Router) (Caps, error) {
	var c Caps
	var missing []error
	for id, p := range c.fields() {
		h, _, ok := r.Lookup(id)
		if !ok {
			missing = append(missing, fmt.Errorf("%w: %s", ai.ErrUnknownCapability, id))
			continue
		}
		*p = h
	}
	if err := errors.Join(missing...); err != nil {
		return Caps{}, fmt.Errorf("aicall: bind: %w", err)
	}
	return c, nil
}

// ParseCache is the optional parse-response cache (HEAD keeps one for 24h);
// *cache.Cache[*ai.ParsedMetadata] satisfies it.
type ParseCache interface {
	Get(key string) (*aitypes.ParsedMetadata, bool)
	Set(key string, value *aitypes.ParsedMetadata)
}

// Options are a Layer's optional parts.
type Options struct {
	// Cache, when set, serves repeat ParseFilename and ParseAudiobook calls.
	Cache ParseCache
	// Enabled, when set, is IsEnabled's answer (books: the enable_ai_parsing
	// setting, read live); nil is always enabled.
	Enabled func() bool
	// BatchTimeout, when set, is how long one endpoint gets to answer a
	// ParseBatch (books: the parse batch timeout setting, read live); nil is the
	// router's own per-attempt timeout.
	BatchTimeout func() time.Duration
}

// Layer is books' AI feature set over one router. Its methods are safe for
// concurrent use.
type Layer struct {
	r    *ai.Router
	caps Caps
	opts Options
}

// New is the layer over r with caps (from Register or Bind on the same r).
func New(r *ai.Router, caps Caps, opts Options) *Layer {
	return &Layer{r: r, caps: caps, opts: opts}
}

// IsEnabled reports whether books' AI features may run (Options.Enabled). It
// says nothing about endpoints: a call with none capable fails with
// ai.ErrNoCapableEndpoint.
func (l *Layer) IsEnabled() bool {
	return l != nil && (l.opts.Enabled == nil || l.opts.Enabled())
}

// ScanReadiness is nil when an AI author scan can run: some endpoint serves
// both the capabilities its phases call, author review and author discovery.
// Otherwise it is the router's refusal for the first one none serves
// (errors.Is ai.ErrNoCapableEndpoint), naming each endpoint and why; a nil
// layer is refused the same way. HEAD refused a scan with no OpenAI key ("AI
// scan pipeline not configured"); this is that check on the router.
func (l *Layer) ScanReadiness() error {
	if l == nil {
		return fmt.Errorf("%w: books has no AI layer", ai.ErrNoCapableEndpoint)
	}
	for _, c := range []ai.Capability{l.caps.AuthorReview, l.caps.AuthorDiscovery} {
		cands, refusals, err := l.r.Candidates(c)
		if err != nil {
			return err
		}
		if len(cands) == 0 {
			return &ai.NoCapableEndpointError{Capability: c.ID(), Refusals: refusals}
		}
	}
	return nil
}

// FilenameParseReady reports whether an endpoint may serve a filename parse now:
// it has the capability ticked and is in no failure cooldown.
func (l *Layer) FilenameParseReady() (bool, error) {
	if !l.IsEnabled() {
		return false, nil
	}
	cands, _, err := l.r.Candidates(l.caps.FilenameParse)
	return len(cands) > 0, err
}

var (
	_ MetadataParser   = (*Layer)(nil)
	_ AuthorReviewer   = (*Layer)(nil)
	_ MetadataReranker = (*Layer)(nil)
)
