// file: internal/server/ai_services.go
// guid: 8e654b86-67c4-43cc-a34b-b9eff2c3975c

package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// AIServices is what books hands the server for its AI features (F7-09 flip
// stage 4a): its AI layer over core's router, the router itself (the
// capability catalog and endpoint state the /ai status routes read) and core's
// integrations registry (the ai instances /ai/test-connection probes). A zero
// AIServices is a server with no AI: every AI feature reads as disabled.
type AIServices struct {
	Layer    *aicall.Layer
	Router   *coreai.Router
	Registry *integrations.Registry
}

// WithAI hands the server books' AI layer and core's AI router and registry.
func WithAI(a AIServices) ServerOption {
	return func(o *serverOptions) { o.ai = a }
}

// keyAILayer is the container name of books' AI layer (an Override, typed
// *aicall.Layer, nil without AI).
const keyAILayer = "ailayer"

// aiServiceDefs are the AI services the rest of the container builds on, all
// over books' AI layer: the embedder (dedup, the metadata scorer), the parser
// the dedup review and the AI scan submit through, and the two metadata
// candidate scorers. Each is a typed nil without a layer, as HEAD's were with
// AI off.
//
// HEAD's ai_backend.* modes chose a client per service here; since the flip
// the endpoint choice is the router's (ai_endpoints, migrated by M6), so no
// mode is read.
func aiServiceDefs() []serviceregistry.ServiceDef {
	return []serviceregistry.ServiceDef{
		{
			Name:   "embedclient",
			Needs:  []string{serviceregistry.KeyEmbeddingStore, keyAILayer},
			Groups: []string{"ai"},
			Build: func(c *serviceregistry.Container) (any, error) {
				layer, _ := serviceregistry.TryGet[*aicall.Layer](c, keyAILayer)
				if layer == nil {
					return (*aicall.Embedder)(nil), nil
				}
				// The cache is the embedding store's text-hash cache, as HEAD's
				// client used. The model is resolved per call from the first
				// books.embed_text candidate (aicall.Layer.EmbedModel).
				if store, _ := serviceregistry.TryGet[*database.EmbeddingStore](c, serviceregistry.KeyEmbeddingStore); store != nil {
					return layer.Embedder("", store), nil
				}
				return layer.Embedder("", nil), nil
			},
		},
		{
			Name:   "llmparser",
			Needs:  []string{keyAILayer},
			Groups: []string{"ai"},
			Build: func(c *serviceregistry.Container) (any, error) {
				layer, _ := serviceregistry.TryGet[*aicall.Layer](c, keyAILayer)
				return layer, nil
			},
		},
		{
			Name:   "metadatascorer",
			Needs:  []string{serviceregistry.KeyConfig, "embedclient", serviceregistry.KeyEmbeddingStore},
			Groups: []string{"ai"},
			Build: func(c *serviceregistry.Container) (any, error) {
				cfg := config.GetConfig(c)
				if !cfg.MetadataScoring.EmbeddingEnabled {
					return (*aicall.EmbeddingScorer)(nil), nil
				}
				emb, _ := serviceregistry.TryGet[*aicall.Embedder](c, "embedclient")
				store, _ := serviceregistry.TryGet[*database.EmbeddingStore](c, serviceregistry.KeyEmbeddingStore)
				if emb == nil || store == nil {
					return (*aicall.EmbeddingScorer)(nil), nil
				}
				return aicall.NewEmbeddingScorer(emb, store), nil
			},
		},
		{
			Name:   "metadatallmscorer",
			Needs:  []string{"llmparser"},
			Groups: []string{"ai"},
			Build: func(c *serviceregistry.Container) (any, error) {
				layer, _ := serviceregistry.TryGet[*aicall.Layer](c, "llmparser")
				if layer == nil {
					return (*aicall.LLMScorer)(nil), nil
				}
				return aicall.NewLLMScorer(layer), nil
			},
		},
	}
}

// aiLayer is books' AI layer, or nil without AI.
func (s *Server) aiLayer() *aicall.Layer { return s.ai.Layer }

// aiParserOrDisabled is the AI layer as the handlers' parser: never nil, and
// never enabled without a layer.
func (s *Server) aiParserOrDisabled() aiParser {
	if s.aiParserOverride != nil {
		return s.aiParserOverride
	}
	if l := s.aiLayer(); l != nil {
		return l
	}
	return handlers.AIParserOrDisabled(nil)
}

// errNoAIEndpointHealthy is a connection test that reached no healthy endpoint.
var errNoAIEndpointHealthy = errors.New("no enabled AI endpoint reported healthy")

// testAIConnection probes every enabled ai integration instance through core's
// registry and passes when one is healthy: POST /ai/test-connection's body,
// re-backed on core (R8). Nil without a registry.
func (s *Server) testAIConnection() func(ctx context.Context) error {
	reg := s.ai.Registry
	if reg == nil {
		return nil
	}
	return func(ctx context.Context) error {
		var errs []error
		n := 0
		for inst := range reg.Instances(integrations.KindAI) {
			if !inst.Enabled {
				continue
			}
			n++
			h, err := reg.Health(ctx, inst.Ref)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", inst.Ref, err))
				continue
			}
			if h.Status == integrations.HealthOK {
				if s.ai.Router != nil {
					s.ai.Router.ObserveProbe(inst.Ref, h)
				}
				return nil
			}
			errs = append(errs, fmt.Errorf("%s: %s", inst.Ref, h.Status))
		}
		if n == 0 {
			return fmt.Errorf("%w: no ai endpoint is configured", errNoAIEndpointHealthy)
		}
		aiServicesLog.Warn("ai connection test: no endpoint healthy: endpoints=%d", n)
		return errors.Join(append([]error{errNoAIEndpointHealthy}, errs...)...)
	}
}

// aiServicesLog is the server AI wiring's log (internal/logger).
var aiServicesLog = logger.New("server.ai")

// AIBatchSinks are where books' batch apply tasks deliver finished AI batches
// (aicall.BatchDeps' sinks), over the services NewServer built. A sink whose
// service is absent is nil, and its apply fails (and is retried) rather than
// dropping results.
type AIBatchSinks struct {
	DedupVerdicts   aicall.DedupVerdictApplier
	AuthorDedupSink aicall.AuthorDedupResultSink
	ScanSink        aicall.ScanBatchSink
	EmbedUpsert     func(database.Embedding) error
	DiagnosticsSink aicall.DiagnosticsResultSink
}

// AIBatchSinks returns the server's batch sinks.
func (s *Server) AIBatchSinks() AIBatchSinks {
	var out AIBatchSinks
	if s.dedupEngine != nil {
		out.DedupVerdicts = s.dedupEngine
	}
	// maintenance.ai-dedup-batch's results are recorded as a completed AI
	// scan, so they land in the same review queue as ai.author-scan's.
	if scanStore := s.aiScanStore; scanStore != nil {
		out.AuthorDedupSink = func(_ context.Context, sourceID string, suggestions []aitypes.AuthorDiscoverySuggestion) error {
			_, err := aiscan.RecordFullScanResults(scanStore, sourceID, suggestions, s.Ops())
			return err
		}
	}
	if s.pipelineManager != nil {
		out.ScanSink = s.pipelineManager
	}
	if es := s.embeddingStore; es != nil {
		out.EmbedUpsert = es.Upsert
	}
	out.DiagnosticsSink = s.DiagnosticsResultSink()
	return out
}
