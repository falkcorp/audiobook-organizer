// file: internal/plugins/maintenance/dedup_ops_head_test.go
// version: 1.0.0
// guid: 118bede6-7968-40bc-942b-01a4390c4155
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) aiDedupBatchDef() sdk.OperationDef {
	sched := "0 0 * * *" // midnight daily
	return sdk.OperationDef{
		ID:          "maintenance.ai-dedup-batch",
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "AI author dedup batch",
		Description: "Submits authors to the OpenAI Batch API for dedup review (50% cheaper, up to 24h turnaround). Results land in the AI author review queue.",
		// ResumeRestart with the job id checkpointed: a resumed run sees it and
		// submits nothing. Until 2026-09-19 this was ResumeDrop and the op
		// polled its own batch for up to 24h with the id only in memory, so a
		// restart abandoned a paid batch (its results were never collected)
		// and the next midnight run paid for another.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.ai-dedup-batch",
		Cancellable:     true,
		Isolate:         false,
		// Submission only; collection and apply belong to the batch poller.
		Timeout:      30 * time.Minute,
		Schedule:     &sched,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapNetworkOpenAI},
		Run:          p.runAIDedupBatch,
	}
}

// runAIDedupBatch is the v2 shell around runAIDedupBatchCore (rule R2 item 2).
func (p *Plugin) runAIDedupBatch(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	if !p.deps.HasAIParsing() {
		return fmt.Errorf("AI parsing is not enabled")
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	jobs := database.GetAIJobs(store)
	if jobs == nil {
		return fmt.Errorf("store %T has no ai_jobs capability; the batch could not be collected after a restart", store)
	}
	cfg := config.Snapshot()
	parser := ai.NewOpenAIParser(&cfg, cfg.OpenAIAPIKey, cfg.EnableAIParsing)
	if !parser.IsEnabled() {
		return fmt.Errorf("AI parsing is not enabled")
	}
	return p.runAIDedupBatchHEAD(ctx, raw, reporter, store, jobs, parser)
}

// runAIDedupBatchHEAD is runAIDedupBatch after it resolved the store, the
// ai_jobs capability and the parser: it decodes HEAD's params and runs the core
// with HEAD's checkpoint. HEAD checkpointed the submitted job id through
// reporter.Checkpoint (submitAuthorDedupOnce's checkpoint argument), and the
// registry merged that checkpoint back into the params of a resumed run, so the
// env's SaveCheckpoint is the reporter's.
func (p *Plugin) runAIDedupBatchHEAD(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter,
	store OpsStore, jobs database.AIJobsStore, submitter t6g4AIBatchSubmitter,
) error {
	var params aiDedupBatchParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("decode params: %w", err)
		}
	}
	base := t6g4HeadBase(reporter, true,
		headT6G4Store{OpsStore: store, deps: p.deps, aiJobs: jobs},
		headT6G4Writer{store: store, aiParser: submitter, aiJobs: jobs})
	base.SaveCheckpoint = reporter.Checkpoint
	res, err := p.runAIDedupBatchCore(ctx, params, aiDedupBatchEnv{t6g4Base: base})
	if err != nil {
		return err
	}
	return opsregistry.ReporterSetResult(reporter, res)
}
