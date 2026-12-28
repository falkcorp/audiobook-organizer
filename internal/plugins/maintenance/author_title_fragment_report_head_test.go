// file: internal/plugins/maintenance/author_title_fragment_report_head_test.go
// guid: 6bf274e0-7f84-44c7-a44f-99eb1d713329

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) authorTitleFragmentScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.author-title-fragment-scan",
		Timeout: 10 * time.Minute,
		Run:     p.runAuthorTitleFragmentScan,
	}
}

func (p *Plugin) runAuthorTitleFragmentScan(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	env := authorTitleFragmentEnv{t6g1Env: t6g1HeadEnv(reporter, true)}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
	}
	return authorTitleFragmentScanCore(ctx, env)
}
