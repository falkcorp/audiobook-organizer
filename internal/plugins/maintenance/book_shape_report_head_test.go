// file: internal/plugins/maintenance/book_shape_report_head_test.go
// version: 1.0.0
// guid: 79b7075d-c013-48c2-ae2a-27e7790efa56
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) bookShapeReportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.book-shape-report",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookShapeReportTitle,
		Description:     t6g2BookShapeReportHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.book-shape-report",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		// 🔴 READ ONLY. CapLibraryWrite is never requested, so a write cannot be
		// authorized even if a future edit tried to make one.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runBookShapeReport,
	}
}

func (p *Plugin) runBookShapeReport(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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
