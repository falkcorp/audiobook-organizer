// file: internal/plugins/maintenance/activity_filter_index_backfill_head_test.go
// version: 1.0.0
// guid: eb26f1f1-7239-4570-b6a2-b2b9a51ab7ce
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// activityFilterIndexBackfillDef — see ActivityFilterIndexBackfillDefID.
//
// BOOT. {"reconcile": true} is the mode Server.startBackfills enqueues on every
// start (bootOps; 04-P6 replaced the reconcileFilterIndexAtBoot goroutine in
// internal/activity/register.go): normally it finds nothing above the
// seen-through mark and is a no-op tagged with opsregistry.NoOpAttr. Its
// liveness is manual (the store's progress callback stamps UpdateProgress at
// most once a second during the gap check and once per reindexed chunk). The
// def declares LivenessManual for both modes: the full backfill's RunItems
// stamps per window itself, so declaring RunItems for it would be wrong for
// the reconcile, which never goes through RunItems.
// A restart mid-reconcile resumes it (ResumeRestart) with the same params.
//
// GATE. The query planner ignores the new indexes until this op has covered
// every window and set database.ActivityFilterIndexBackfillKey; until then
// filtered queries take the old budgeted scan (now flagged partial when it
// truncates). Rows written by a build that has the indexes are indexed by
// Record itself, so the plan only has to reach "now" at plan time: its last
// window is open-ended anyway.
//
// CONCURRENCY. A delete racing a window that has already read the row would
// re-create that row's index keys after the delete removed them: a GHOST key.
// Ghost keys never change an answer — the planner Gets every candidate's
// primary row and skips a missing one, and RepairActivityIndexes deletes them
// nightly — they only cost space until then. To keep them rare the op shares
// maintenance.cleanup-activity-log's ConcurrencyKey with every OP that deletes
// activity rows: cleanup, compact, nightly compact and recompact. The one
// deleter that was not an op, the HTTP library wipe, was removed with its
// route (01-P81a); any ghost keys from a deleter outside the ops are handled
// as above.
// Within the op, windows are disjoint timestamp ranges, so the RunItems
// workers never write the same key.
//
// RESUME. ResumeRestart with a contiguous-completion watermark. Each window is
// idempotent (its writes are Sets of the exact bytes Record writes) and its last
// commit is synced before the item returns, so the watermark never names a
// window whose writes could be lost.
func (p *Plugin) activityFilterIndexBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              ActivityFilterIndexBackfillDefID,
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Backfill activity filter indexes",
		Description:     activityFilterIndexBackfillHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-activity-log",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         6 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runActivityFilterIndexBackfill,
	}
}

func (p *Plugin) runActivityFilterIndexBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params activityFilterIndexBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("activity-filter-index-backfill: params: %w", err)
		}
	}
	if params.Reconcile && params.Force {
		return errT6g1ReconcileWithForce
	}
	env := activityFilterEnv{
		t6g1Env:        t6g1HeadEnv(reporter, true),
		Items:          t6g1HeadItems(reporter),
		SaveCheckpoint: reporter.Checkpoint,
	}
	if store := p.deps.ActivityFilterIndexBackfiller(); store != nil {
		a := t6g1HeadActivity{store}
		env.Store, env.Writer = a, a
	}
	res, err := activityFilterIndexBackfillCore(ctx, params, env)
	var setErr error
	if res != nil {
		setErr = opsregistry.ReporterSetResult(reporter, *res)
	}
	if err != nil {
		return err
	}
	if setErr != nil && !res.AlreadyDone {
		return fmt.Errorf("activity-filter-index-backfill: persist result: %w", setErr)
	}
	return setErr
}
