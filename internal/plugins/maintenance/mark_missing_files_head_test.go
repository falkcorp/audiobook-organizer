// file: internal/plugins/maintenance/mark_missing_files_head_test.go
// guid: f489cdb7-e4b5-474b-8669-b6b94a4fc280

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

func (p *Plugin) markMissingFilesDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.mark-missing-files",
		Preview: previewtest.PreviewSpec{Params: markMissingParams{}},
		// 4h, the retired job's budget (maintenance.DefaultPolicy). The undeclared
		// default is 120 minutes, which is a regression for the job's callers: the
		// stat sweep covers every book_file row of a ~726k-row library over a NAS,
		// and an apply then re-stats and rewrites each flipped book.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runMarkMissingFiles(ctx, raw, reporter)
		},
	}
}

// runMarkMissingFiles is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMarkMissingFiles(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params markMissingParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("mark-missing-files: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := markMissingFilesEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply),
		Items:    t6g5HeadItems(reporter),
		Lease:    p.t6g5HeadLease(reporter),
	}
	_, err := runMarkMissingFilesCore(ctx, params, env)
	return err
}
