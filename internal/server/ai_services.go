// file: internal/server/ai_services.go
// guid: 8e654b86-67c4-43cc-a34b-b9eff2c3975c

package server

import (
	"context"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"golang.org/x/sync/errgroup"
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

// testAIConnection probes every enabled ai integration instance through core's
// registry for POST /ai/test-connection (R8). Nil without a registry.
func (s *Server) testAIConnection() func(ctx context.Context) []handlers.AIEndpointCheck {
	reg := s.ai.Registry
	if reg == nil {
		return nil
	}
	return func(ctx context.Context) []handlers.AIEndpointCheck {
		var refs []integrations.Ref
		checks := []handlers.AIEndpointCheck{}
		for inst := range reg.Instances(integrations.KindAI) {
			if !inst.Enabled {
				continue
			}
			name := inst.Name
			if name == "" {
				name = string(inst.Ref.Instance)
			}
			refs = append(refs, inst.Ref)
			checks = append(checks, handlers.AIEndpointCheck{Name: name})
		}
		// A dead endpoint takes the whole probe timeout, so they are asked at once.
		var g errgroup.Group
		g.SetLimit(8)
		for i, ref := range refs {
			g.Go(func() error {
				h, err := reg.Health(ctx, ref)
				switch {
				case err != nil:
					aiServicesLog.Warn("ai connection test: probe %s: %v", ref, err)
					checks[i].Detail = "not checked"
				case h.Status == integrations.HealthOK:
					checks[i].OK = true
					if s.ai.Router != nil {
						s.ai.Router.ObserveProbe(ref, h)
					}
				default:
					checks[i].Detail = strings.ReplaceAll(h.Status.String(), "_", " ")
					if h.Message != "" {
						checks[i].Detail += ": " + strings.ReplaceAll(h.Message, "_", " ")
					}
				}
				return nil
			})
		}
		_ = g.Wait() // no func returns an error
		return checks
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
