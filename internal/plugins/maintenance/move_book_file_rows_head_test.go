// file: internal/plugins/maintenance/move_book_file_rows_head_test.go
// guid: 8ec55f4c-9a38-4981-8637-febe4d20a1f2

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type mbfParams struct {
	Moves       []mbfMove `json:"moves"`
	DryRunSnake *bool     `json:"dry_run,omitempty"`
	DryRun      *bool     `json:"dryRun,omitempty"`
}

func (p mbfParams) dryRun() (bool, error) {
	return opmode.ResolveDryRun(mbfOpID, p.DryRunSnake, p.DryRun)
}

func (p *Plugin) moveBookFileRowsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          mbfOpID,
		Preview:     sdk.PreviewSpec{Params: mbfParams{}},
		DisplayName: "Move book_file rows to another book",
		Description: "Reassigns named book_file rows to a named book: {\"moves\":[{\"row_id\":..., \"to_book_id\":...}]} " +
			"(optional from_book_id pins the current owner). Keeps every field of the row (hashes, size, fingerprints), " +
			"sets the track number from the filename, and recomputes both books' duration and size. Refuses missing or " +
			"soft-deleted books, iTunes paths or iTunes-linked rows, filenames without a track number (unless the file is " +
			"the target's own file_path and the target has no present row), and a track the target already has. A move with " +
			"trashed_source:true and from_book_id takes the target's own file from a soft-deleted book; put_back_track:N " +
			"with from_book_id undoes that. Never deletes anything and never changes Book.FilePath. DRY-RUN BY DEFAULT: " +
			"{\"dry_run\":false} to write.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  mbfOpID,
		Writes:          []sdk.Resource{sdk.ResBookFiles},
		// A re-run is safe: a moved row is found under its new owner and
		// refused as a self-move.
		ResumePolicy: sdk.ResumeRequeue,
		Cancellable:  true,
		// The move list is small and walked by hand; each plan step and each
		// target's apply reports progress.
		Liveness:     sdk.LivenessManual,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runMoveBookFileRows,
	}
}

// runMoveBookFileRows is the v2 shell: HEAD's strict params decode and mode
// resolution, then the shared core.
func (p *Plugin) runMoveBookFileRows(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
		if sErr := registry.ReporterSetResult(reporter, report); sErr != nil {
			reporter.Logger().Warn(mbfOpName+": result not persisted", "err", sErr)
		}
	}
	return runErr
}

// t6g5MbfHeadProgress stamps liveness through the reporter. A failed progress write
// is logged, not fatal: it loses a progress line, never a row. HEAD-only: the
// native shell's progress is rc.Progress, which has no write to fail.
func t6g5MbfHeadProgress(reporter sdk.Reporter) func(done, total int, msg string) {
	return func(done, total int, msg string) {
		if reporter == nil {
			return
		}
		if err := reporter.UpdateProgress(done, total, msg); err != nil {
			reporter.Logger().Warn(mbfOpName+": progress not recorded", "err", err)
		}
	}
}
