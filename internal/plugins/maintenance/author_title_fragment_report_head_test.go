// file: internal/plugins/maintenance/author_title_fragment_report_head_test.go
// version: 1.0.0
// guid: 6bf274e0-7f84-44c7-a44f-99eb1d713329
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorTitleFragmentScanDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-title-fragment-scan",
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Author title-fragment scan",
		Description: authorTitleFragmentHelp,
		// ResumeDrop: a read-only report is cheap to re-trigger, and a resumed run
		// would only repeat the same reads.
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-title-fragment-scan",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         10 * time.Minute,
		// No Schedule: manual trigger only.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runAuthorTitleFragmentScan,
	}
}

func (p *Plugin) runAuthorTitleFragmentScan(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := authorTitleFragmentEnv{t6g1Env: t6g1HeadEnv(reporter, true)}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
	}
	return authorTitleFragmentScanCore(ctx, env)
}
