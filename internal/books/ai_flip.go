// file: internal/books/ai_flip.go
// guid: 74a54124-55dc-417f-b14d-0d287f01799f

package books

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"
)

// Books' AI on core's router (F7-09 flip stage 4a). registerIntegrations
// registers the 13 capabilities and binds their handles (m.aiCaps) when the
// kernel hands a router; Register builds the AI layer over them for the server
// (server.WithAI) and, once the server exists, registers the five batch apply
// tasks with the server's sinks.

// aiParseCacheTTL is how long a filename or audiobook parse is served from the
// layer's cache (HEAD's aiResponseCacheTTL).
const aiParseCacheTTL = 24 * time.Hour

// aiTaskLedger is the TaskLedger rows of the batch apply kinds, none without
// the flip.
func aiTaskLedger() []tasks.Kind {
	if !integrationsFlipOn() {
		return nil
	}
	return aicall.BatchApplyKinds()
}

// reasonAIBatchApply is the None reason of books' batch apply kinds.
const reasonAIBatchApply = "An AI batch apply (F7-09): core's batch poll starts it as books' system actor when a books batch job finishes (ai.BatchApplyTask), and HEAD applied the same results in-process from its batch poller with no start route, so there is no HEAD gate to keep; Start (core:integrations.manage) is its whole gate."

// aiStartCoRequirements are the rows of the batch apply kinds, none without
// the flip. Kept apart from the generated books rows, like the derived builds:
// the apply kinds are not in the task lists HEAD's oracle derives those from.
func aiStartCoRequirements() []tasks.StartCoRequirement {
	var out []tasks.StartCoRequirement
	for _, k := range aiTaskLedger() {
		out = append(out, tasks.StartCoRequirement{Kind: k, None: reasonAIBatchApply})
	}
	return out
}

// bindAI binds books' capability handles on the kernel's router, after
// registerIntegrations registered them. No router (a boot without the
// integrations engine) binds nothing.
func (m *booksModule) bindAI(r *module.Registrar) error {
	router := r.Deps().AI
	if router == nil {
		return nil
	}
	caps, err := aicall.Bind(router)
	if err != nil {
		return fmt.Errorf("books: %w", err)
	}
	m.aiCaps, m.aiRouter = &caps, router
	return nil
}

// aiServices is the server's WithAI: the layer over the bound capabilities,
// gated by enable_ai_parsing and served from a 24h parse cache. Zero without a
// router.
func (m *booksModule) aiServices(deps module.Deps) server.AIServices {
	if m.aiCaps == nil || deps.AI == nil {
		return server.AIServices{}
	}
	layer := aicall.New(deps.AI, *m.aiCaps, aicall.Options{
		Cache:        cache.New[*aitypes.ParsedMetadata]("ai_response", aiParseCacheTTL),
		Enabled:      aiParsingEnabled(deps.Config),
		BatchTimeout: scanner.AIParseBatchTimeout,
	})
	return server.AIServices{Layer: layer, Router: deps.AI, Registry: deps.Integrations}
}

// aiParsingEnabled reads modules.books.ai.enable_ai_parsing from the module's
// config at each call, through Deps.Config rather than the config.AppConfig
// façade (the appconfig ratchet). With no config boot (acc nil) or the key
// unregistered it is HEAD's default, true, as enableAIParsingAt reads it for
// M6; a value that does not decode reads false.
func aiParsingEnabled(acc module.ConfigReads) func() bool {
	return func() bool {
		if acc == nil {
			return true
		}
		ks, ok := acc.Lookup(gateEnableAIParsing)
		if !ok || len(ks.Effective) == 0 {
			return true
		}
		var on bool
		if err := json.Unmarshal(ks.Effective, &on); err != nil {
			return false
		}
		return on
	}
}

// aiRes is a books resource.
func aiRes(rs ...bookres.Resource) []tasks.Resource {
	out := make([]tasks.Resource, len(rs))
	for i, r := range rs {
		out[i] = tasks.Res("books", string(r))
	}
	return out
}

// aiBatchTasks is the batch apply tasks over srv's sinks, which
// registerTaskLists registers with the task lists. With
// no bound capabilities (no router) there is nothing to apply.
func (m *booksModule) aiBatchTasks(srv *server.Server) []tasks.Definition {
	if m.aiCaps == nil {
		return nil
	}
	sinks := srv.AIBatchSinks()
	return aicall.BatchTasks(*m.aiCaps, aicall.BatchDeps{
		// Verdicts update the candidates and may auto-merge a pair.
		DedupVerdicts: sinks.DedupVerdicts,
		DedupEffects:  tasks.Writes(aiRes(bookres.ReviewItems, bookres.Books, bookres.BookFiles)...),
		// The library-wide author dedup lands as a completed AI scan.
		AuthorDedupSink:    sinks.AuthorDedupSink,
		AuthorDedupEffects: tasks.Writes(aiRes(bookres.AIScans)...),
		ScanSink:           sinks.ScanSink,
		ScanEffects:        tasks.Writes(aiRes(bookres.AIScans)...),
		EmbedUpsert:        sinks.EmbedUpsert,
		EmbedEffects:       tasks.Writes(aiRes(bookres.Embeddings)...),
		DiagnosticsSink:    sinks.DiagnosticsSink,
		DiagnosticsEffects: tasks.Writes(aiRes(bookres.AIJournal)...),
	})
}
