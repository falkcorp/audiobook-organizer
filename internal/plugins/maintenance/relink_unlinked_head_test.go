// file: internal/plugins/maintenance/relink_unlinked_head_test.go
// version: 1.0.0
// guid: ac31a7ed-3be7-4f93-a518-90d06a79030b
// last-edited: 2026-12-07

// Package maintenance — op maintenance.relink-unlinked-books.
//
// Detects and repairs the library's largest single integrity gap: a Book row
// that exists, whose FilePath RESOLVES on disk, but which owns ZERO book_file
// rows. A whole-library survey on 2026-08-05 found 17,149 of 44,886 books
// (38.2%) in this state.
//
// WHY NO EXISTING OP CATCHES THIS. reconcile.scan flags a book only
// when os.Stat on its path FAILS (reconcile.go). These all stat fine, so it
// walks past every one of them and reports the library healthy.
// maintenance.orphan-book-files-cleanup handles the opposite direction
// (book_file rows with no parent Book), and file-integrity-check needs rows that
// by definition do not exist here.
//
// 🔴 WHY THIS MUST RUN BEFORE regroup-shattered-ai. That producer derives each
// candidate's DurationSec by SUMMING its book_file rows. Its series-guard
// membersAreBookLength — the check that stops distinct novels being merged into
// one book — cannot fire when that sum is zero. 97.5% of the review queue was
// made of zero-file books, so the guard was inert and the queue was built on
// blank evidence. Relinking restores the signal the classifier depends on.
//
// UNLINKED, NOT ORPHANED. Of 4,655 such paths checked on disk, 4,321 resolved to
// a real file, 332 to a directory, and 2 were missing. The remedy is therefore
// to CREATE the missing book_file row, never to delete the book.
//
// DRY RUN BY DEFAULT (owner decision D3). Nothing is written unless the caller
// passes {"apply": true}.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) relinkUnlinkedBooksDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.relink-unlinked-books",
		Preview:         sdk.PreviewSpec{Params: relinkParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Relink unlinked books (detect · repair)",
		Description:     relinkUnlinkedBooksHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.relink-unlinked-books",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         120 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapLibraryWrite},
		Run:             p.runRelinkUnlinkedBooks,
	}
}

func (p *Plugin) runRelinkUnlinkedBooks(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params := relinkParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	env := relinkUnlinkedBooksEnv{t6g6Env: t6g6HeadEnv(reporter, params.Apply)}
	// A nil OpsStore leaves the env's store and writer nil (a typed-nil adapter
	// would hide it), so the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
	}
	return relinkUnlinkedBooksCore(ctx, params, env)
}
