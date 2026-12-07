// file: internal/server/bulk_apply_preview_head_test.go
// version: 1.0.0
// guid: 03ab3001-5acd-4a6f-8fee-015fd306202b
// last-edited: 2026-12-07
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
// fail-on-write store exempts nothing else. Since 01-P81i no route serves the
// rows; the finished operation's message carries the summary.
//
// The decision it reports comes from planCachedApply / planOpResultApply, the
// same functions the real applies call, so the preview cannot disagree with
// the apply about which candidate is taken or whether the gate lets it through.

package server

import (
	"context"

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
