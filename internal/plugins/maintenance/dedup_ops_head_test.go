// file: internal/plugins/maintenance/dedup_ops_head_test.go
// guid: 118bede6-7968-40bc-942b-01a4390c4155

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) aiDedupBatchDef() headops.OperationDef {
	return headops.OperationDef{
		ID: "maintenance.ai-dedup-batch",
		// Submission only; collection and apply belong to the batch poller.
		Timeout: 30 * time.Minute,
		Run:     p.runAIDedupBatch,
	}
}

// runAIDedupBatch is the v2 shell around runAIDedupBatchCore (rule R2 item 2).
// HEAD built an OpenAI parser from config here; that client is gone at the
// F7-09 flip, so the shell's tests drive runAIDedupBatchHEAD with a submitter.
func (p *Plugin) runAIDedupBatch(context.Context, json.RawMessage, taskkit.Reporter) error {
	return fmt.Errorf("AI parsing is not enabled")
}

// runAIDedupBatchHEAD is runAIDedupBatch after it resolved the store and the
// submitter: it decodes HEAD's params and runs the core with HEAD's
// checkpoint. HEAD checkpointed the submitted job id through
// reporter.Checkpoint (submitAuthorDedupOnce's checkpoint argument), and the
// registry merged that checkpoint back into the params of a resumed run, so the
// env's SaveCheckpoint is the reporter's.
func (p *Plugin) runAIDedupBatchHEAD(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter,
	store OpsStore, submitter t6g4AIBatchSubmitter,
) error {
	var params aiDedupBatchParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("decode params: %w", err)
		}
	}
	base := t6g4HeadBase(reporter, true,
		headT6G4Store{OpsStore: store, deps: p.deps, aiParser: submitter},
		headT6G4Writer{store: store, aiParser: submitter})
	base.SaveCheckpoint = reporter.Checkpoint
	res, err := p.runAIDedupBatchCore(ctx, params, aiDedupBatchEnv{t6g4Base: base})
	if err != nil {
		return err
	}
	return headops.ReporterSetResult(reporter, res)
}
