// file: internal/plugins/maintenance/metadata_cache_reap_head_test.go
// guid: 6e1a899a-a4c2-46eb-a9a6-ec7aa5499cae

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
)

type metadataCacheReapParams struct {
	// Apply must be explicitly true to delete. Default false = report only.
	Apply bool `json:"apply"`
	// Max bounds deletes per run. <=0 uses metadataCacheReapDefaultMax.
	Max int `json:"max"`
	// ReportPath overrides where the per-row TSV lands.
	ReportPath string `json:"reportPath"`
}

func (p *Plugin) metadataCacheReapDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.metadata-cache-reap",
		Preview: previewtest.PreviewSpec{Params: metadataCacheReapParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runMetadataCacheReap(ctx, raw, reporter)
		},
	}
}

// runMetadataCacheReap is the v2 shell: HEAD's lenient params decode and its
// "database not initialized" checks, then the shared core.
func (p *Plugin) runMetadataCacheReap(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params metadataCacheReapParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("metadata-cache-reap: decode params: %w", err)
		}
	}
	if p.deps.MetadataCacheStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := metadataCacheReapEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Items: t6g5HeadItems(reporter)}
	_, err := runMetadataCacheReapCore(ctx, metadataCacheReapInput{Max: params.Max, ReportPath: params.ReportPath}, env)
	return err
}
