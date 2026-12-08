// file: internal/plugins/maintenance/author_whitespace_collision_report_head_test.go
// version: 1.0.0
// guid: a8e8a081-2b15-40f9-b82c-31cc426166c1
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorWhitespaceCollisionReportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-whitespace-collision-report",
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Author whitespace-collision report",
		Description: authorWhitespaceCollisionHelp,
		// ResumeRequeue: a read-only report, so a re-run after a restart is cheap and safe.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-whitespace-collision-report",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         10 * time.Minute,
		// No Schedule: manual trigger only.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runAuthorWhitespaceCollisionReport,
	}
}

func (p *Plugin) runAuthorWhitespaceCollisionReport(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := authorWhitespaceCollisionEnv{t6g1Env: t6g1HeadEnv(reporter, true)}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g1HeadStore{store}
	}
	return authorWhitespaceCollisionReportCore(ctx, env)
}
