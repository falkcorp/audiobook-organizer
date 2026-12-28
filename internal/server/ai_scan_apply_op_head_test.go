// file: internal/server/ai_scan_apply_op_head_test.go
// guid: 0f28c718-c4f3-4d17-8a05-5c1452462221

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterAIScanApplyOp registers the "ai.author-scan-apply" v2 OperationDef.
func (s *Server) RegisterAIScanApplyOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.aiScanApplyDef())
}

// aiScanApplyDef is HEAD's definition; its rationale is on aiScanApplyNative.
func (s *Server) aiScanApplyDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              handlers.AIScanApplyDefID,
		Preview:         opsregistry.PreviewSpec{Params: handlers.AIScanApplyOpParams{}},
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "ai",
		DisplayName:     "AI Scan Apply",
		Description:     "Merges the authors of the selected AI scan results into their keep author, honouring locked author names, and marks the results that merged as applied.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// Interactive: a person pressed Apply and is waiting on it.
		NoWarmupWait: true,
		Timeout:      2 * time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-10-13; re-audited
		// 2026-12-07): results already marked applied are skipped, and for the
		// in-flight one mergeAuthorsInto counts an id already tombstoned into the
		// same keep as merged, so a re-run never merges twice.
		ResumePolicy: opsregistry.ResumeRequeue,
		// The SAME key as entities.author-merge: both rewrite book_authors and
		// delete authors, and the registry serializes runs that share a key, so an
		// Authors-view merge cannot interleave with this one on the same rows.
		ConcurrencyKey: "entities.author-merge",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p handlers.AIScanApplyOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("ai.author-scan-apply: decode params: %w", err)
				}
			}
			// Omitted means a preview (owner rule 2026-09-25); the HTTP handler
			// sends dry_run=false for a real apply.
			dryRun, modeErr := opmode.ResolveDryRun(handlers.AIScanApplyDefID, p.DryRun, p.DryRunCamel)
			if modeErr != nil {
				return modeErr
			}
			if p.ScanID == 0 {
				return fmt.Errorf("ai.author-scan-apply: scan_id is required")
			}
			h := headAIScanApply{s: s}
			env := aiScanApplyEnv{t7Env: t7HeadEnv(reporter, !dryRun), Store: h, Writer: h, StandDown: s.t7HeadAuthorStandDown(taskkit.OpID(reporter))}
			_, err := aiScanApplyCore(ctx, p, dryRun, env)
			return err
		},
	}
}
