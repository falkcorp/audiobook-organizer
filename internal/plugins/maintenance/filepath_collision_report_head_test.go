// file: internal/plugins/maintenance/filepath_collision_report_head_test.go
// guid: 2f1d1b49-9ec1-48e1-a091-908daea53695

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) filePathCollisionReportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.filepath-collision-report",
		Timeout: 30 * time.Minute,
		Run:     p.runFilePathCollisionReport,
	}
}

// runFilePathCollisionReport is the v2 shell around runFilePathCollisionReportCore (rule R2 item 2).
func (p *Plugin) runFilePathCollisionReport(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params filePathCollisionReportParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := runFilePathCollisionReportCore(ctx, params, filePathCollisionEnv{
		t6g4Base: t6g4HeadBase(reporter, false, headT6G4Store{OpsStore: store, deps: p.deps}, nil),
	})
	return err
}
