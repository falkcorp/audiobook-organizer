// file: internal/plugins/maintenance/narrator_split_joined_head_test.go
// guid: a5e105e8-e7f4-46f7-92b9-b8007bdc24c3

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) splitJoinedNarratorsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.split-joined-narrators",
		Preview: previewtest.PreviewSpec{Params: splitJoinedNarratorsParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runSplitJoinedNarrators,
	}
}

func (p *Plugin) runSplitJoinedNarrators(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return err
	}
	var params splitJoinedNarratorsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	report, err := p.splitJoinedNarratorsResumed(ctx, params, reporter, resume)
	// Persist the report even when the run failed: a partial apply's counts
	// and the dry run's per-book preview are what the owner reviews, and until
	// 2026-09-23 this discarded them, so GET /operations/:id/result had
	// nothing and the preview existed only in memory.
	if serr := headops.ReporterSetResult(reporter, report); serr != nil {
		reporter.Logger().Warn("split-joined-narrators: report not persisted", "err", serr)
	}
	return err
}

// splitJoinedNarratorsResumed is the v2 shell: HEAD's "database not
// initialized" check, then the shared core. resume is what an interrupted
// earlier attempt of the run spent of Limit (zero for a fresh run).
func (p *Plugin) splitJoinedNarratorsResumed(ctx context.Context, params splitJoinedNarratorsParams, reporter taskkit.Reporter, resume runcap.Resume) (splitJoinedReport, error) {
	if p.deps.OpsStore() == nil {
		return splitJoinedReport{}, fmt.Errorf("database not initialized")
	}
	env := splitJoinedNarratorsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Lease: p.t6g5HeadLease(reporter), Resume: resume}
	return splitJoinedNarratorsCore(ctx, params, env)
}
