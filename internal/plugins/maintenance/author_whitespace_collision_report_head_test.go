// file: internal/plugins/maintenance/author_whitespace_collision_report_head_test.go
// guid: a8e8a081-2b15-40f9-b82c-31cc426166c1

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) authorWhitespaceCollisionReportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.author-whitespace-collision-report",
		Timeout: 10 * time.Minute,
		Run:     p.runAuthorWhitespaceCollisionReport,
	}
}

func (p *Plugin) runAuthorWhitespaceCollisionReport(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	env := authorWhitespaceCollisionEnv{t6g1Env: t6g1HeadEnv(reporter, true)}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g1HeadStore{store}
	}
	return authorWhitespaceCollisionReportCore(ctx, env)
}
