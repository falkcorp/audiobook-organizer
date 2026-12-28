// file: internal/plugins/maintenance/missing_file_repair_head_test.go
// guid: 8463facd-08fc-4cf3-a4b6-2b38d2038a94

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) missingFileRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.missing-file-repair",
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Missing file report",
		Description: "REPORT ONLY — this operation never deletes anything. It stats every " +
			"book_file row, groups the dead ones per book, and reports what needs a human " +
			"decision. Deletion was removed on 2026-08-19 after the full-population audit " +
			"found that rows this op classified as safe to prune are the only pointer to " +
			"files that exist on disk under a different name. Passing {\"apply\": true} is " +
			"an error, not a no-op.",
		// ResumeRequeue: report-only (apply is refused), so a re-run is just the stat sweep again.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.missing-file-repair",
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// 🔴 CapLibraryWrite REMOVED 2026-08-19. This op reports; it does not write.
		// Declaring the capability it no longer needs would leave the door open for
		// a future edit to walk back through it without anyone re-deciding.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runMissingFileRepair,
	}
}

func (p *Plugin) runMissingFileRepair(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	// Decode first: a bad body must fail the op before the store is touched.
	var params missingFileRepairParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("missing-file-repair: parse params: %w", err)
	}

	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}

	env := missingFileRepairEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, false), Items: t6g5HeadItems(reporter)}
	_, err := runMissingFileRepairCore(ctx, params, env)
	return err
}
