// file: internal/plugins/maintenance/version_group_primary_report_head_test.go
// version: 1.0.0
// guid: 30c4d5b9-d0f6-4ea1-832b-34efb43b3e0f
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) versionGroupPrimaryReportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.version-group-primary-report",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Version-group primary report",
		Description:     versionGroupPrimaryReportHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.version-group-primary-report",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         10 * time.Minute,
		// No Schedule: manual trigger only.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runVersionGroupPrimaryReport,
	}
}

func (p *Plugin) runVersionGroupPrimaryReport(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := versionGroupPrimaryReportCore(ctx, versionGroupPrimaryReportEnv{t6g7Env: t6g7HeadEnv(reporter, false), Store: store})
	return err
}
