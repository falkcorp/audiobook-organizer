// file: internal/plugins/maintenance/intro_transcribe_head_test.go
// guid: a216a970-0833-4a98-90f7-aa68f5febdb2

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) introTranscribeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.transcribe-book-intros",
		Preview: previewtest.PreviewSpec{Params: introTranscribeParams{}},
		Timeout: 10 * time.Hour,
		Run:     p.runIntroTranscribe,
	}
}

// runIntroTranscribe is the v2 shell around runIntroTranscribeCore (rule R2 item 2).
func (p *Plugin) runIntroTranscribe(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params introTranscribeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.intro-transcribe: decode params: %w", err)
		}
	}
	// One mode for every path in the core; omitted = preview.
	dryRun, err := opmode.ResolveDryRun("maintenance.transcribe-book-intros", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	// No SaveCheckpoint: HEAD's CheckpointFn was never called at the page
	// concurrency (see the note after the page loop), so the def restarts from
	// zero and says so in internal/arch's restartWithoutCheckpoint.
	_, err = p.runIntroTranscribeCore(ctx, params, introTranscribeEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}).withStats(headT6G4Stats{store: store}),
	})
	return err
}
