// file: internal/plugins/maintenance/metadata_head_test.go
// guid: 978dbc8c-8188-4fe6-aaa3-d0bac81ec60f

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// metadataRefreshDef is HEAD's definition; its rationale is on metadataRefreshKind.
func (p *Plugin) metadataRefreshDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.metadata-refresh",
		Timeout: 4 * time.Hour,
		Run:     p.runMetadataRefresh,
	}
}

// runMetadataRefresh is the v2 shell of maintenance.metadata-refresh.
func (p *Plugin) runMetadataRefresh(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	env := runMetadataRefreshEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, true), Hold: p.t6g5HeadHold(reporter)}
	_, err := runMetadataRefreshCore(ctx, struct{}{}, env)
	return err
}
