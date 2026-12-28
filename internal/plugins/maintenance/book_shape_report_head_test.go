// file: internal/plugins/maintenance/book_shape_report_head_test.go
// guid: 79b7075d-c013-48c2-ae2a-27e7790efa56

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) bookShapeReportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.book-shape-report",
		Timeout: 2 * time.Hour,
		Run:     p.runBookShapeReport,
	}
}

func (p *Plugin) runBookShapeReport(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params bookShapeReportParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	env := headT6G2Wire(headT6G2Env(p, reporter), p, store)
	env.Items = headT6G2Items(reporter, bookShapeConcurrency(params.Concurrency))
	_, err := runBookShapeReportCore(ctx, params, env)
	return err
}
