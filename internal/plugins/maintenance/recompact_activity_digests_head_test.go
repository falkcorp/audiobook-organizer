// file: internal/plugins/maintenance/recompact_activity_digests_head_test.go
// version: 1.0.0
// guid: 42ffde62-3103-4eee-b450-a598c3bf04f5
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// recompactActivityDigestsDef is the admin "recompact digests" action.
//
// WHY AN OP AND NOT A HANDLER. Until 2026-09-10 POST /admin/recompact-digests
// (now retired) re-derived every digest inside the HTTP request — the same shape the
// Activity page's Compact button had until PR #3214, and the same failure:
// on a store with years of digests across two backends the request outlives
// any browser timeout and the caller cannot tell whether the work is still
// going. As an op the request answers in milliseconds with an op id and the
// work is visible in the operations list.
//
// LIVENESS. LivenessNone with an explicit budget, not LivenessManual. The
// store's RecompactDigests is one blocking call with no progress
// callback of its own (it checks ctx between digests but reports nothing), so
// there is nothing to forward to UpdateProgress mid-run. Declaring
// LivenessManual would invite the five-minute never_reported strike that
// killed the nightly cleanup until #3214; declaring the truth — coarse
// granularity, here is the budget — is the accurate choice. Digests are one row per day per source, so the work is
// bounded by days of history, not by row volume; 1h is a ceiling, not an
// estimate.
//
// CONCURRENCY. Shares cleanup-activity-log's key so it never rewrites a digest
// that compaction is building at the same moment.
func (p *Plugin) recompactActivityDigestsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              RecompactActivityDigestsDefID,
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 60 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Recompact activity digests",
		Description:     recompactActivityDigestsHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cleanup-activity-log",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runRecompactActivityDigests,
	}
}

func (p *Plugin) runRecompactActivityDigests(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	env := recompactActivityDigestsEnv{
		t6g6Env: t6g6HeadEnv(reporter, true),
		Writer:  t6g6HeadWriter{deps: p.deps},
	}
	_, err := recompactActivityDigestsCore(ctx, env)
	return err
}
