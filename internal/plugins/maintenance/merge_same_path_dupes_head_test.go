// file: internal/plugins/maintenance/merge_same_path_dupes_head_test.go
// guid: fbc9b70e-65c2-4502-bc1e-83c54da21c2b

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
)

func (p *Plugin) mergeSamePathDupesDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.merge-same-path-dupes",
		Preview: previewtest.PreviewSpec{Params: mergeSamePathParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runMergeSamePathDupes(ctx, raw, reporter)
		},
	}
}

// runMergeSamePathDupes is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMergeSamePathDupes(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return fmt.Errorf("merge-same-path-dupes: %w", err)
	}
	var params mergeSamePathParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("merge-same-path-dupes: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := mergeSamePathDupesEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Items: t6g5HeadItems(reporter), Resume: resume}
	_, err = runMergeSamePathDupesCore(ctx, params, env)
	return err
}
