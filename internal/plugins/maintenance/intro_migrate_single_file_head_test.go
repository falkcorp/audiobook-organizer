// file: internal/plugins/maintenance/intro_migrate_single_file_head_test.go
// guid: e37690a3-451d-4b7a-98b0-7ab19224f63e

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) introMigrateSingleFileDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.intro-migrate-single-file",
		Preview: previewtest.PreviewSpec{Params: introMigrateParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runIntroMigrateSingleFile,
	}
}

// runIntroMigrateSingleFile is the v2 shell around runIntroMigrateSingleFileCore (rule R2 item 2).
func (p *Plugin) runIntroMigrateSingleFile(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
