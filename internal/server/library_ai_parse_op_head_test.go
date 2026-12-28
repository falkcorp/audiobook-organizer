// file: internal/server/library_ai_parse_op_head_test.go
// guid: 0333b6f1-6e6b-46f1-b70d-d0baf4324c97

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterLibraryAIParseOp registers HEAD's "library.ai-parse" def and wires
// the scanner's enqueue hook to it. Only the HEAD-mode test fixtures call it;
// production wires the hook in wireOpRegistry.
//
// Gated on reg being the server's OWN registry, because writing a process
// global from a registration function is otherwise a trap: op_params_decode_test.go
// and friends register every op against a zero-value &Server{} and a throwaway
// registry, and an ungated assignment would leave the live hook pointing at a
// dead test registry for the rest of the package's test binary.
func (s *Server) RegisterLibraryAIParseOp(reg *opsregistry.Registry) error {
	if err := reg.RegisterOp(s.libraryAIParseDef()); err != nil {
		return err
	}
	if s.opRegistry == nil || s.opRegistry != reg {
		logger.WarnCtx(context.Background(), "library.ai-parse registered without wiring the scanner enqueue hook (not the server's own registry); scans will parse AI candidates inline")
		return nil
	}
	wireAIParseQueue(s.starter())
	return nil
}

// libraryAIParseDef is HEAD's definition; its rationale is on libraryAIParseNative.
func (s *Server) libraryAIParseDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryAIParseOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "AI Filename Parsing",
		Description:     "Parses titles, authors, series and narrators out of filenames using the configured LLM, for books the metadata extractor could not fill in.",
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		// ResumeRequeue (it was ResumeDrop until 2026-12-07): an interrupted batch
		// re-runs from the start with the same candidates. Its writes only fill
		// empty fields, so a re-run is idempotent; the cost is repeat LLM calls for
		// the books (at most 200) the cut-off run had already parsed. Dropping lost
		// work: a book organize has titled since closes the nomination gate and
		// would not come back.
		//
		// Still load-bearing for the next scan: the scan-cache skip in
		// ProcessBooksParallel returns BEFORE the nomination check, so the scan
		// WITHHOLDS the processed stamp for every book it nominates and only the AI
		// phase writes it, once a parse has actually been attempted.
		ResumePolicy: opsregistry.ResumeRequeue,
		// Same permission library.scan declares. Without it this op is reachable
		// by anything holding the route's blanket scan.trigger, and it is both a
		// paid-LLM trigger and a metadata write path (the params are
		// caller-supplied and the saver fills empty row fields from them).
		Permissions: []auth.Permission{auth.PermScanTrigger},
		// Serialized against itself, and only itself. A scan can queue dozens
		// of these in a single run; with a shared key they form an orderly
		// backlog behind one worker instead of opening dozens of concurrent
		// LLM connections. This is the "just have them queue in the background"
		// behaviour, and it also keeps the inter-batch pacing in
		// ai_batch_phase.go meaningful -- pacing inside one operation is
		// pointless if twenty operations ignore each other.
		//
		// Deliberately NOT "library.scan": sharing that key would make AI
		// parsing block the next scan, which is the exact coupling being
		// removed here.
		ConcurrencyKey: libraryAIParseOpID,
		// 4h. One operation is aiParseEnqueueChunk (200) books, split by
		// ai_batch_phase into calls of ai_backend.parse_batch_size (default 20)
		// with a 2s delay between them: ~10 calls plus 20s of pacing at the
		// default -- minutes, not hours, against a healthy backend.
		//
		// The call count is NOT fixed, and that matters for this ceiling. A
		// CPU-only backend needs a much smaller batch to fit its per-batch
		// deadline, and 200 books at parse_batch_size=4 is 50 calls, not 10.
		// Worst case within the clamps: 50 calls x the 4m timeout ceiling is
		// still comfortably inside 4h, so the ceiling holds across the whole
		// configurable range rather than only at the default.
		Timeout: 4 * time.Hour,
		Capabilities: []opsregistry.Capability{
			opsregistry.CapLibraryRead,
			opsregistry.CapLibraryWrite,
			// Both, because newAIParser picks the backend from live config at
			// run time: llm_mode=local goes to the configured Ollama base URL
			// (generic), anything else goes to api.openai.com. Declaring only
			// one would fail whichever deployment chose the other.
			opsregistry.CapNetworkOpenAI,
			opsregistry.CapNetworkGeneric,
		},
		Run: func(ctx context.Context, params json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryAIParseParams
			if len(params) > 0 {
				if err := json.Unmarshal(params, &p); err != nil {
					return fmt.Errorf("decode params for library.ai-parse: %w", err)
				}
			}
			return libraryAIParseCore(ctx, p, libraryAIParseEnv{t7Env: t7HeadEnv(reporter, true), Writer: headLibraryAIParseWriter{}})
		},
	}
}
