// file: internal/plugins/maintenance/intro_migrate_single_file_head_test.go
// version: 1.0.0
// guid: e37690a3-451d-4b7a-98b0-7ab19224f63e
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) introMigrateSingleFileDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.intro-migrate-single-file",
		Preview:         sdk.PreviewSpec{Params: introMigrateParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Migrate intro transcripts to single-file books",
		Description:     "Tier 0 of the per-file intro backfill. Copies the book-level intro transcript onto the book's one BookFile row, for the ~33,780 single-file books (75.3% of the library). Zero GPU: it is a copy, not a transcription. Multi-file books are deliberately refused because the book-level transcript does not record which file produced it and the silence-retry path may have used file 2. Defaults to dry_run=true; pass dry_run=false to write.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.intro-migrate-single-file",
		// UpdateBookFile whole-row write-back on BookFile rows (reads Books).
		Writes:      []sdk.Resource{sdk.ResBookFiles},
		Reads:       []sdk.Resource{sdk.ResBooks},
		Cancellable: true,
		Isolate:     false,
		Timeout:     2 * time.Hour,
		// Pure DB work, no Whisper: pages complete in seconds, so the default
		// 5-minute no-progress watchdog is generous already. Left explicit so a
		// future change that adds I/O here has to think about it.
		ProgressTimeout: 5 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runIntroMigrateSingleFile,
	}
}

// runIntroMigrateSingleFile is the v2 shell around runIntroMigrateSingleFileCore (rule R2 item 2).
func (p *Plugin) runIntroMigrateSingleFile(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params introMigrateParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.intro-migrate-single-file: decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.intro-migrate-single-file", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	_, err = p.runIntroMigrateSingleFileCore(ctx, params, introMigrateEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}
