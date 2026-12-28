// file: internal/plugins/maintenance/credits_backfill_head_test.go
// guid: 78fe4439-bbf5-4da7-83eb-836c88039db6

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) creditsBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          creditsBackfillOpID,
		Preview:     sdk.PreviewSpec{Params: creditsBackfillParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Author/narrator credits backfill",
		Description: "DRY RUN unless {\"apply\": true}. Fills and repairs the book_authors / book_narrators credit lists " +
			"from the flat fields so every list reader sees the same credits: an empty join gets Book.AuthorID (or the " +
			"Book.Author snapshot), a missing AuthorID is put first, positions are renumbered with AuthorID as the " +
			"tie-breaker, an empty narrator junction gets util.CleanNarratorCredit(Narrator) (or NarratorsJSON), and a " +
			"missing AuthorID or stale snapshot is set from the join. Never creates an author; creates a narrator from a " +
			"split credit only with allow:[\"narrator_new_from_split\"]. Dangling, tombstoned and combined ids, non-people " +
			"narrator credits and junction/column disagreements are listed for review, not written. Doctor Who / Big " +
			"Finish / Torchwood books are held. Every write is journaled " +
			"(pre-image of both lists and the four flat fields) and undone by the operation's revert. book_ids and limit " +
			"apply a cohort first (the first limit eligible ids in sorted order, dry run and apply alike; a book_ids run still plans the whole library, so spellings are counted over all of it). The result " +
			"(GET /operations/:id/result) carries every class's count and before/after samples, and each class's book ids " +
			"are paged from GET /operations/:id/class-lists/:class; books_to_reidentify counts the " +
			"books whose AuthorID change makes the store re-identify them (provider quota). Declares a books write, so " +
			"the dispatcher runs it alone against other book-writing operations (scan, organize, metadata apply), a dry " +
			"run included (the registry declares writes per operation, not per mode); a full apply can hold that gate " +
			"for hours.",
		// ResumeRestart: every item is idempotent (a written book plans clean),
		// so a restart re-runs the pass and writes only what is left; the
		// written lists of earlier attempts come back from the journal.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		// Shares the census's key: a census running while the backfill writes
		// would count a half-written library.
		ConcurrencyKey: "maintenance.credit-census",
		Reads:          []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		// Writes is declared for the op, not per mode: the registry has no
		// per-mode resource set. A DRY RUN therefore also holds the books write
		// slot, and while a preview runs (a full library read pass) the
		// dispatcher keeps the other book-writing operations (scan, organize,
		// metadata apply) waiting, although the preview writes nothing. Only an
		// apply takes the scan stand-down.
		Writes:      []sdk.Resource{sdk.ResBooks},
		Cancellable: true,
		// A full apply rewrites ~55k book rows (one synced batch each); the
		// read pass alone is the census's cost. Generous, and a timeout loses
		// nothing: the re-run is idempotent.
		Timeout:      12 * time.Hour,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runCreditsBackfill,
	}
}

// runCreditsBackfill is the v2 shell of maintenance.credits-backfill.
func (p *Plugin) runCreditsBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params creditsBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	// The class id lists are stored beside the operation, not in its result
	// (t6g3PersistCreditsBackfillResult), so the store must be able to keep them:
	// found out here, before an apply writes a book, not after hours of it.
	if _, ok := database.AsCapability[database.OpRowStore](p.deps.OperationQueueStore()); !ok {
		return fmt.Errorf("credits backfill: the operation store %T cannot keep the class id lists (database.OpRowStore)",
			p.deps.OperationQueueStore())
	}
	if params.Apply {
		if _, ok := database.AsCapability[database.BookCreditsModifier](ops); !ok {
			return fmt.Errorf("cannot apply: store is %T, which cannot write a book's credits and row together "+
				"(ModifyBookCredits), and no store in its decorator chain can", ops)
		}
	}
	base := p.t6g3HeadBase(ctx, reporter, params.Apply)
	base.OpID = registry.ReporterOpID(reporter)
	env := t6g3CreditsCoreEnv(base, repairsGuardTags(p.deps), headT6g3CBEngine{ctx: ctx, reporter: reporter, scan: p.deps})
	env.StoreResult = func(res *creditsBackfillResult) error {
		return headops.ReporterSetResult(reporter, res)
	}
	_, err := creditsBackfillCore(ctx, params, env)
	return err
}

// headT6g3CBEngine is t6g3CBEngine over HEAD's reporter and the registry's stand-down.
type headT6g3CBEngine struct {
	ctx      context.Context
	reporter sdk.Reporter
	scan     ScanController
}

func (e headT6g3CBEngine) Log(level slog.Level, msg string, attrs ...slog.Attr) {
	_ = e.reporter.Log(level, msg, attrs...)
}

func (e headT6g3CBEngine) Progress(done, total int, msg string) {
	_ = e.reporter.UpdateProgress(done, total, msg)
}

func (e headT6g3CBEngine) Checkpoint(params creditsBackfillParams) { _ = e.reporter.Checkpoint(params) }

func (e headT6g3CBEngine) Items(workers int) t6g3ItemsFunc {
	return t6g3HeadItems(e.ctx, e.reporter, workers)
}

func (e headT6g3CBEngine) Beat(ctx context.Context) error {
	return registry.ScanStandDownCheckpoint(ctx)
}

func (e headT6g3CBEngine) Hold(ctx context.Context, reason string) (t6g3CBHold, error) {
	h, err := headops.HoldScanStandDown(ctx, e.scan, e.reporter, reason)
	if err != nil {
		return nil, err
	}
	return headT6g3CBHold{h}, nil
}

type headT6g3CBHold struct{ h *headops.ScanStandDownHold }

func (h headT6g3CBHold) Context() context.Context { return h.h.Context() }

func (h headT6g3CBHold) Lost() bool { return h.h.Lost() }

func (h headT6g3CBHold) Release() { h.h.Release() }

func (h headT6g3CBHold) Items(workers int) t6g3ItemsFunc {
	return t6g3HeadItems(h.h.Context(), h.h.Reporter(), workers)
}
