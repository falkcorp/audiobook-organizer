// file: internal/plugins/maintenance/move_book_file_rows_head_test.go
// guid: 8ec55f4c-9a38-4981-8637-febe4d20a1f2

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

type mbfParams struct {
	Moves       []mbfMove `json:"moves"`
	DryRunSnake *bool     `json:"dry_run,omitempty"`
	DryRun      *bool     `json:"dryRun,omitempty"`
}

func (p mbfParams) dryRun() (bool, error) {
	return opmode.ResolveDryRun(mbfOpID, p.DryRunSnake, p.DryRun)
}

func (p *Plugin) moveBookFileRowsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      mbfOpID,
		Preview: previewtest.PreviewSpec{Params: mbfParams{}},
		Run:     p.runMoveBookFileRows,
	}
}

// runMoveBookFileRows is the v2 shell: HEAD's strict params decode and mode
// resolution, then the shared core.
func (p *Plugin) runMoveBookFileRows(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params mbfParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("%s: decode params: %w", mbfOpName, err)
	}
	dryRun, err := params.dryRun()
	if err != nil {
		return err
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := moveBookFileRowsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, !dryRun), Lease: p.t6g5HeadLease(reporter)}
	env.Progress = t6g5MbfHeadProgress(reporter)
	report, runErr := runMoveBookFileRowsCore(ctx, mbfInput{Moves: params.Moves}, env)
	if report != nil {
		if sErr := headops.ReporterSetResult(reporter, report); sErr != nil {
			reporter.Logger().Warn(mbfOpName+": result not persisted", "err", sErr)
		}
	}
	return runErr
}

// t6g5MbfHeadProgress stamps liveness through the reporter. A failed progress write
// is logged, not fatal: it loses a progress line, never a row. HEAD-only: the
// native shell's progress is rc.Progress, which has no write to fail.
func t6g5MbfHeadProgress(reporter taskkit.Reporter) func(done, total int, msg string) {
	return func(done, total int, msg string) {
		if reporter == nil {
			return
		}
		if err := reporter.UpdateProgress(done, total, msg); err != nil {
			reporter.Logger().Warn(mbfOpName+": progress not recorded", "err", err)
		}
	}
}
