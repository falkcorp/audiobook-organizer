// file: internal/server/bulk_apply_preview_head_test.go
// guid: 03ab3001-5acd-4a6f-8fee-015fd306202b
//
// The bulk-apply DRY RUN: "metadata.bulk-apply-preview".
//
// For every book in scope it reports what a bulk apply would do — the
// candidate it would take, the certainty gate's verdict (internal/applygate),
// the per-field changes after locked fields are stripped, and whether the
// file sequel would rename and to where — WITHOUT applying anything.
//
// READ-ONLY. It writes no book, author, series, tag, file, field state,
// change history or metadata cache. The single thing it writes is its own
// report: one OperationResult row per book under the preview op's id. Those
// rows are op bookkeeping, not library state, and the dry-run test's
// fail-on-write store exempts nothing else. GET
// /api/v1/operations/:id/results serves them.
//
// The decision it reports comes from planCachedApply / planOpResultApply, the
// same functions the real applies call, so the preview cannot disagree with
// the apply about which candidate is taken or whether the gate lets it through.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// runBulkApplyPreview runs the core on a reporter and the three collaborators the
// dry-run tests fake separately.
func runBulkApplyPreview(
	ctx context.Context,
	reporter opsregistry.Reporter,
	svc previewSummarySvc,
	books claimBookReader,
	results previewResultStore,
	opID string,
	p bulkApplyPreviewParams,
) error {
	env := t7HeadEnv(reporter, true)
	env.OpID = opID
	return bulkApplyPreviewCore(ctx, p, bulkApplyPreviewEnv{t7Env: env, Store: previewParts{svc, books, results}, Writer: results})
}

// RegisterBulkApplyPreviewOp registers "metadata.bulk-apply-preview".
func (s *Server) RegisterBulkApplyPreviewOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bulkApplyPreviewDef())
}

// bulkApplyPreviewDef is HEAD's definition; its rationale is on bulkApplyPreviewNative.
func (s *Server) bulkApplyPreviewDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              bulkApplyPreviewOpID,
		Liveness:        opsregistry.LivenessRunItems,
		Plugin:          "metadata",
		DisplayName:     "Preview Bulk Metadata Apply (dry run)",
		Description:     "Dry run of a bulk metadata apply: works out, for each book, the candidate it would take, the certainty gate's verdict, the field changes and any rename, without applying anything. The finished operation's message gives the counts.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// Requeue, not Restart: the preview holds no checkpoint state and writes
		// nothing to the library, so a run cut off by a restart is simply
		// replaced by a fresh one. Unspecified is refused by the registry, and
		// a refused registration stops the server from starting at all.
		ResumePolicy: opsregistry.ResumeRequeue,
		// Its own key: a preview never waits behind a real apply, and never
		// merges into one (it declares no MergeQueuedParams).
		ConcurrencyKey: bulkApplyPreviewOpID,
		Permissions:    []auth.Permission{auth.PermLibraryView},
		// Read-only: no CapLibraryWrite, no CapFilesWrite, and no scan
		// stand-down hold — a preview can run while a scan does.
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p bulkApplyPreviewParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("bulk-apply-preview: decode params: %w", err)
				}
			}
			svc := s.metadataFetchService
			if svc == nil {
				return fmt.Errorf("bulk-apply-preview: metadata fetch service not initialized")
			}
			results := s.Ops()
			return bulkApplyPreviewCore(ctx, p, bulkApplyPreviewEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Store:  previewParts{svc, s.storeForWiring(), results},
				Writer: results,
			})
		},
	}
}
