// file: internal/plugins/maintenance/file_intro_transcribe_head_test.go
// guid: 4acf17f4-fbe4-4423-9ca4-fcec7c05e71f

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

func (p *Plugin) fileIntroTranscribeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      fileIntroOpID,
		Preview: previewtest.PreviewSpec{Params: fileIntroParams{}},
		Timeout: 30 * 24 * time.Hour,
		Run:     p.runFileIntroTranscribe,
	}
}

// runFileIntroTranscribe is the v2 shell around runFileIntroTranscribeCore (rule R2 item 2).
func (p *Plugin) runFileIntroTranscribe(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	var params fileIntroParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", fileIntroOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(fileIntroOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	_, err = p.runFileIntroTranscribeCore(ctx, params, fileIntroEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}).withStats(headT6G4Stats{store: store}),
	})
	return err
}
