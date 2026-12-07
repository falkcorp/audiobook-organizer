// file: internal/plugins/maintenance/dedupe_book_file_rows_head_test.go
// version: 1.0.0
// guid: d09bf115-f61c-4c7e-9cd6-ff623410de67
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) dedupeBookFileRowsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.dedupe-book-file-rows",
		Preview:         sdk.PreviewSpec{Params: DedupeBookFileRowsParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "De-duplicate book_file rows",
		Description:     "Finds books holding MORE THAN ONE book_file row for the same file_path and removes the redundant rows, then recomputes the book's aggregates. Duplicated rows inflate a book's total duration and file size by the duplication factor. Optional: book_ids scopes the run; cross_folder:true also deletes a missing row whose basename and size match exactly one present row in the same book; remove_row_ids removes named rows that have an identical-hash present twin (or confirmed_duplicate:true). Dry-run by default — pass {\"apply\": true} to delete.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.dedupe-book-file-rows",
		// Declared write-set (dispatcher Gate 3b): never runs beside another op
		// that rewrites book_file rows, e.g. maintenance.fs-regroup-xml, which
		// looks a path up and then creates a row for it.
		Writes:      []sdk.Resource{sdk.ResBookFiles},
		Cancellable: true,
		Isolate:     false,
		Timeout:     2 * time.Hour,
		// The registry watchdog cancels an op that goes ProgressTimeout without an
		// UpdateProgress stamp (default 5m — see
		// internal/operations/registry/watchdog.go). The first full production run
		// was killed at book 19/194 by exactly that:
		//
		//   registry: strike recorded kind=stuck message="no progress for 5m12s"
		//   registry: canceling stuck op
		//
		// Per-book cost is highly variable — a book with 47 duplicate rows does far
		// more work than one with 2 — so a single heavy book could exceed the window
		// on its own. Liveness is now primarily handled by RunItems, which stamps
		// UpdateProgress on every book completion; this override remains as defence
		// in depth for one book pathological enough to outlast even that, and it
		// matches the precedent malformed-m4b-transcode (backfill.go) set for a
		// slow-but-healthy per-item op.
		ProgressTimeout: 30 * time.Minute,
		// DEFENCE IN DEPTH, NOT THE GUARD. Dispatcher Gate 4
		// (internal/operations/registry/dispatcher.go) defers DISPATCH while a
		// named def is RUNNING. It cannot see a QUEUED library.scan, and it
		// cannot be conditional on params.Apply — so it would also hold back a
		// harmless dry run. The real protection is the in-run refusal at the top
		// of runDedupeBookFileRows; this only narrows the window at dispatch.
		DependsOn:    []string{"library.scan"},
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runDedupeBookFileRows,
	}
}

// runDedupeBookFileRows is the v2 shell around runDedupeBookFileRowsCore (rule R2 item 2).
func (p *Plugin) runDedupeBookFileRows(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params DedupeBookFileRowsParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := p.runDedupeBookFileRowsCore(ctx, params, dedupeBookFileRowsEnv{
		t6g4Base: t6g4HeadBase(reporter, params.Apply,
			headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}
