// file: internal/plugins/maintenance/library_state_repair_head_test.go
// guid: 2827fc94-6942-4dc4-8fc7-3c91ee538862

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// dryRun is the effective mode. A disagreement between the two spellings is
// refused up front by runRepairLibraryState; opmode.ResolveDryRun pairs that
// error with true, so a caller that skips the check still fails toward preview.
func (p libraryStateRepairParams) dryRun() bool {
	dry, _ := opmode.ResolveDryRun("maintenance.repair-library-state", p.DryRun, p.DryRunCamel)
	return dry
}

func (p *Plugin) repairLibraryStateDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.repair-library-state",
		Preview:     sdk.PreviewSpec{Params: libraryStateRepairParams{}},
		Plugin:      "maintenance",
		DisplayName: "Repair stale library_state on already-organized books",
		Description: "Writes library_state=\"organized\" on books that are already under RootDir and " +
			"carry organized_file_hash but whose state was stamped back to the scanner's creation " +
			"default. Moves NO files. Never touches organized_source, iTunes paths, or a state " +
			"outside its allowlist. DEFAULT DRY RUN: pass {\"dry_run\": false} to write.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.repair-library-state",
		// Book rows, and the merge redirect of a book this makes visible
		// (merge.MakeListed). No book_file row is written.
		Writes: []sdk.Resource{sdk.ResBooks, sdk.Resource(bookres.SyncIdentity), sdk.Resource(bookres.UserState)},
		// ResumeRequeue: an apply interrupted by a restart re-runs from the start.
		// That is cheap and safe — a repaired row now reads "organized" and is
		// simply not selected again, which is also what makes "re-run after a
		// partial apply finishes the rest" true.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessRunItems,
		Cancellable:  true,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runRepairLibraryState(ctx, raw, reporter)
		},
	}
}

// runRepairLibraryState is the v2 shell: HEAD's strict params decode and mode
// resolution, then the shared core.
func (p *Plugin) runRepairLibraryState(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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

func (p *Plugin) finishLibraryStateRepair(reporter sdk.Reporter, res *libraryStateRepairResult) error {
	if err := headops.ReporterSetResult(reporter, res); err != nil {
		reporter.Logger().Debug("repair-library-state: result not persisted", "err", err)
	}
	return reporter.UpdateProgress(res.BooksScanned, max(res.BooksScanned, 1), libraryStateRepairMessage(res))
}
