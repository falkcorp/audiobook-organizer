// file: internal/metafetch/lifecycle.go
// guid: 2c269a2a-6b58-4ce0-a78e-55fc48ea30e3

package metafetch

import (
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// Deps are the metafetch service's optional dependencies, built by NewServer
// after the service itself. A nil field leaves its feature off: the scoring
// tiers, the dedup hooks or the activity records just don't fire.
type Deps struct {
	// DedupEngine is config-gated (no AI layer, no embedding store).
	DedupEngine *dedup.Engine
	// Scorer is the embedding tier, gated on metadata_scoring.embedding_enabled.
	Scorer *aicall.EmbeddingScorer
	// LLMScorer is the rerank tier, present whenever books has an AI layer; the
	// per-search use_rerank flag and MetadataLLMScoringEnabled gate whether it
	// fires.
	LLMScorer *aicall.LLMScorer
	// Activity is present when a DatabasePath is set.
	Activity *activity.Service
	// OpenLibrary is the OL dump service.
	OpenLibrary *OpenLibraryService
}

// Wire hands the service its optional dependencies. Safe on a nil service.
func (mfs *Service) Wire(d Deps) {
	if mfs == nil {
		return
	}
	if d.DedupEngine != nil {
		mfs.SetDedupEngine(d.DedupEngine)
		slog.Info("metafetch: dedup engine wired")
	}
	if d.Scorer != nil {
		mfs.SetMetadataScorer(d.Scorer)
		slog.Info("Metadata candidate scoring embedding tier enabled")
	}
	if d.LLMScorer != nil {
		mfs.SetMetadataLLMScorer(d.LLMScorer)
	}
	if d.Activity != nil {
		mfs.SetActivityService(d.Activity)
	}
	// OL dump store — local-first lookups. olservice opens the store lazily on
	// first EnsureStore, and reopens it after a delete, so what is wired is the
	// service's live-store accessor, not a store: lookups go to whichever store
	// is open when they run, and to the network while none is.
	if d.OpenLibrary != nil {
		mfs.wireOpenLibrary(d.OpenLibrary)
	}
}
