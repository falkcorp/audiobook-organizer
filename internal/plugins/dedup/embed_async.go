// file: internal/plugins/dedup/embed_async.go
// version: 2.3.1
// guid: b1c2d3e4-f5a6-7890-bcde-f01234567890
// last-edited: 2026-12-06

// T018: embed_async.go is a thin wrapper that delegates to runEmbedScanMode
// (in embed_scan.go) with async=true.
//
// Deprecated (T018): Both op IDs remain registered for one release so that
// existing callers that trigger "dedup.embed-async" by ID continue to work.
// New callers should use dedup.embed-scan with {"async": true}.

package dedup

import (
	"context"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// embedAsyncKind is rule R3's native kind for dedup.embed-async.
const embedAsyncKind = tasks.Kind("books.dedup.embed-async")

// embedAsyncHelp is the definition's description, HEAD's and the native kind's
// Help (rule R5: verbatim).
const embedAsyncHelp = "Deprecated: delegates to dedup.embed-scan with async=true. Submits all un-embedded books to the OpenAI Batch API. Results arrive within 24 hours and are ingested automatically."

// embedAsyncCore is the body shared by both shells. Skip if the backend is not
// OpenAI — the OpenAI Batch API is quota-dead now that Ollama/bge-m3 is the
// primary embedding backend — before anything else, the engine check included.
func embedAsyncCore(ctx context.Context, env embedScanEnv) (embedScanResult, error) {
	if config.AppConfig.Embedding.BaseURL != "" || config.AppConfig.OpenAIAPIKey == "" {
		logger.WarnCtx(ctx, "dedup.embed-async skipped: no OpenAI backend configured (Ollama/local embedding is primary)", "base_url", config.AppConfig.Embedding.BaseURL)
		return embedScanResult{}, nil
	}
	env.Async = true
	return embedScanCore(ctx, env)
}
