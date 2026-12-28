// file: internal/plugins/maintenance/metadata_head_test.go
// guid: 978dbc8c-8188-4fe6-aaa3-d0bac81ec60f

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// metadataRefreshDef is HEAD's definition; its rationale is on metadataRefreshKind.
func (p *Plugin) metadataRefreshDef() sdk.OperationDef {
	sched := "0 6 * * *" // 06:00 daily
	return sdk.OperationDef{
		ID:              "maintenance.metadata-refresh",
		FormerIDs:       []string{"scheduler.metadata-refresh"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Metadata refresh scan",
		Description:     "Counts and logs books with incomplete metadata (no author or no title). Read-only: it fetches and changes nothing.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.metadata-refresh",
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapNetworkGeneric},
		Run:             p.runMetadataRefresh,
	}
}

// runMetadataRefresh is the v2 shell of maintenance.metadata-refresh.
func (p *Plugin) runMetadataRefresh(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := runMetadataRefreshEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, true), Hold: p.t6g5HeadHold(reporter)}
	_, err := runMetadataRefreshCore(ctx, struct{}{}, env)
	return err
}
