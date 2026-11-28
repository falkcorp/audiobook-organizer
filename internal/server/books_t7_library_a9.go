// file: internal/server/books_t7_library_a9.go
// version: 1.0.0
// guid: 2c8f5a13-6e47-4b90-a1d2-7f3e9b05c846
// last-edited: 2026-11-28

package server

// Group A's ninth cluster: ai.author-scan. RunAIAuthorScan is
// aiscan.PipelineManager.RunScan, which drives the multi-pass pipeline over the
// ai_scans store only: every store write in internal/aiscan is a call on
// Server.aiScanStore's *database.AIScanStore (CreatePhase, SavePhaseData,
// SavePhaseArtifact, SetResultKeepIDs, UpdatePhaseStatus, UpdateScanOperationID,
// UpdateScanStatus; pipeline.go, keep.go, cross_validation.go, external_results.go,
// roleflags.go), and the main store the pipeline holds is the read-only
// aiscan.Store (GetAllAuthors, GetAuthorByID, GetAllAuthorBookCounts,
// GetBooksByAuthorIDWithRoleCore). The OpenAI calls it makes are the kind's network
// capability, not a store write. The row is therefore {ai_scans}, which is also
// what HEAD declared.

import (
	"context"
	"strconv"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7AIAuthorScanRow is the row of RunAIAuthorScan, and so of the kind.
func booksT7AIAuthorScanRow() []ops.Resource { return []ops.Resource{ops.ResAIScans} }

// booksT7LibraryRowsA9 are this file's gated methods, by method.
func booksT7LibraryRowsA9() writer.Rows {
	return writer.Rows{"RunAIAuthorScan": booksT7AIAuthorScanRow()}
}

// RunAIAuthorScan runs the pipeline for the scan as headAIAuthorScanWriter does
// (PipelineManager.RunScan), as one gated write of the scan's ai_scans row. The
// run's own error, ErrScanCanceled included, comes back through the gate as it
// is, so the core's caller still tells a cancel from a failure. A preview run is
// refused before the pipeline: a scan is a paid whole-library LLM pass.
func (a *booksT7Writer) RunAIAuthorScan(ctx context.Context, scanID int, sink aiscan.ProgressSink) error {
	if err := a.a.need("RunAIAuthorScan", "pipelineManager"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "RunAIAuthorScan", writer.Ref(string(ops.ResAIScans), strconv.Itoa(scanID)), func() error {
		return headAIAuthorScanWriter{pm: a.a.s.pipelineManager}.RunAIAuthorScan(ctx, scanID, sink)
	})
}

func init() { booksT7Built["RunAIAuthorScan"] = true }
