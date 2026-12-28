// file: internal/plugins/maintenance/library_state_repair_head_test.go
// guid: 2827fc94-6942-4dc4-8fc7-3c91ee538862

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// dryRun is the effective mode. A disagreement between the two spellings is
// refused up front by runRepairLibraryState; opmode.ResolveDryRun pairs that
// error with true, so a caller that skips the check still fails toward preview.
func (p libraryStateRepairParams) dryRun() bool {
	dry, _ := opmode.ResolveDryRun("maintenance.repair-library-state", p.DryRun, p.DryRunCamel)
	return dry
}

func (p *Plugin) repairLibraryStateDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.repair-library-state",
		Preview: previewtest.PreviewSpec{Params: libraryStateRepairParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runRepairLibraryState(ctx, raw, reporter)
		},
	}
}

// runRepairLibraryState is the v2 shell: HEAD's strict params decode and mode
// resolution, then the shared core.
func (p *Plugin) runRepairLibraryState(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params libraryStateRepairParams
	if err := decodeStrictParams(rawParams, &params); err != nil {
		return fmt.Errorf("repair-library-state: decode params: %w", err)
	}
	if _, err := opmode.ResolveDryRun("maintenance.repair-library-state", params.DryRun, params.DryRunCamel); err != nil {
		return err
	}
	env := libraryStateRepairEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, !params.dryRun()),
		Items:    t6g5HeadItems(reporter),
	}
	in := libraryStateRepairInput{IncludeSuspicious: params.IncludeSuspicious, OnlyPrimary: params.OnlyPrimary, BookIDs: params.BookIDs}
	res, err := runRepairLibraryStateCore(ctx, in, env)
	if err != nil {
		return err
	}
	return p.finishLibraryStateRepair(reporter, &res)
}

func (p *Plugin) finishLibraryStateRepair(reporter taskkit.Reporter, res *libraryStateRepairResult) error {
	if err := headops.ReporterSetResult(reporter, res); err != nil {
		reporter.Logger().Debug("repair-library-state: result not persisted", "err", err)
	}
	return reporter.UpdateProgress(res.BooksScanned, max(res.BooksScanned, 1), libraryStateRepairMessage(res))
}
