// file: internal/plugins/maintenance/version_group_primary_report_head_test.go
// guid: 30c4d5b9-d0f6-4ea1-832b-34efb43b3e0f

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) versionGroupPrimaryReportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.version-group-primary-report",
		Timeout: 10 * time.Minute,
		Run:     p.runVersionGroupPrimaryReport,
	}
}

func (p *Plugin) runVersionGroupPrimaryReport(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := versionGroupPrimaryReportCore(ctx, versionGroupPrimaryReportEnv{t6g7Env: t6g7HeadEnv(reporter, false), Store: store})
	return err
}
