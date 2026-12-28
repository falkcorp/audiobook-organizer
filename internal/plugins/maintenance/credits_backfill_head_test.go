// file: internal/plugins/maintenance/credits_backfill_head_test.go
// guid: 78fe4439-bbf5-4da7-83eb-836c88039db6

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) creditsBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      creditsBackfillOpID,
		Preview: previewtest.PreviewSpec{Params: creditsBackfillParams{}},
		// A full apply rewrites ~55k book rows (one synced batch each); the
		// read pass alone is the census's cost. Generous, and a timeout loses
		// nothing: the re-run is idempotent.
		Timeout: 12 * time.Hour,
		Run:     p.runCreditsBackfill,
	}
}

// runCreditsBackfill is the v2 shell of maintenance.credits-backfill.
func (p *Plugin) runCreditsBackfill(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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
	if _, ok := database.AsCapability[database.OpRowStore](p.deps.OpsStore()); !ok {
		return fmt.Errorf("credits backfill: the operation store %T cannot keep the class id lists (database.OpRowStore)",
			p.deps.OpsStore())
	}
	if params.Apply {
		if _, ok := database.AsCapability[database.BookCreditsModifier](ops); !ok {
			return fmt.Errorf("cannot apply: store is %T, which cannot write a book's credits and row together "+
				"(ModifyBookCredits), and no store in its decorator chain can", ops)
		}
	}
	base := p.t6g3HeadBase(ctx, reporter, params.Apply)
	base.OpID = taskkit.OpID(reporter)
	env := t6g3CreditsCoreEnv(base, repairsGuardTags(p.deps), headT6g3CBEngine{ctx: ctx, reporter: reporter, scan: p.scans()})
	env.ClassLists = headCBClassLists{ops.(database.OpRowStore)}
	env.Ledger = &cbMemLedger{}
	if d, ok := p.deps.(t6g3CBDeps); ok && d.ledger != nil {
		env.Ledger = d.ledger
	}
	env.StoreResult = func(res *creditsBackfillResult) error {
		return headops.ReporterSetResult(reporter, res)
	}
	_, err := creditsBackfillCore(ctx, params, env)
	return err
}

// headT6g3CBEngine is t6g3CBEngine over HEAD's reporter and the registry's stand-down.
type headT6g3CBEngine struct {
	ctx      context.Context
	reporter taskkit.Reporter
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
	return headops.ScanStandDownCheckpoint(ctx)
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

// headCBClassLists keeps the run's class id lists in an OpRowStore, as the
// native kind keeps them in its own run rows (runClassLists).
type headCBClassLists struct{ rows database.OpRowStore }

func (c headCBClassLists) SaveClassLists(opID string, lists map[string][]string) (*database.ClassListSummary, error) {
	return database.SaveClassLists(c.rows, opID, lists)
}

func (c headCBClassLists) ClearClassLists(opID string) error {
	return database.ClearClassLists(c.rows, opID)
}
