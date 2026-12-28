// file: internal/plugins/maintenance/dedup_triage_head_test.go
// guid: ef814fd6-9750-4102-a02b-716f9a1ec15e

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

func (p *Plugin) dedupExactTriageDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.dedup-exact-triage",
		Preview: previewtest.PreviewSpec{Params: dedupExactTriageParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runDedupExactTriage,
	}
}

// runDedupExactTriage is the v2 shell around runDedupExactTriageCore (rule R2 item 2).
func (p *Plugin) runDedupExactTriage(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params dedupExactTriageParams
	if p.deps.HasDedupEngine() && len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := p.runDedupExactTriageCore(ctx, params, dedupExactTriageEnv{
		t6g4Base: t6g4HeadBase(reporter, params.Apply,
			headT6G4Store{deps: p.deps}, headT6G4Writer{deps: p.deps}),
	})
	return err
}
