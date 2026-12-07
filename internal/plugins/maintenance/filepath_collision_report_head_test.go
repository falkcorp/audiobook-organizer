// file: internal/plugins/maintenance/filepath_collision_report_head_test.go
// version: 1.0.0
// guid: 2f1d1b49-9ec1-48e1-a091-908daea53695
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) filePathCollisionReportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.filepath-collision-report",
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Book.FilePath collision report",
		Description: "Enumerates every book's FilePath and reports how many books share a " +
			"FilePath with another book -- the population a future write path must check " +
			"before trusting Book.FilePath as an identity signal (e.g. as a repoint source). " +
			"REPORT-ONLY: takes no action and modifies nothing.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.filepath-collision-report",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		// 🔴 READ ONLY. No CapLibraryWrite is ever requested, so the op cannot
		// write even if a future edit tried to.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runFilePathCollisionReport,
	}
}

// runFilePathCollisionReport is the v2 shell around runFilePathCollisionReportCore (rule R2 item 2).
func (p *Plugin) runFilePathCollisionReport(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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
