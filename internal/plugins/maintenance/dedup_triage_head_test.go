// file: internal/plugins/maintenance/dedup_triage_head_test.go
// version: 1.0.0
// guid: ef814fd6-9750-4102-a02b-716f9a1ec15e
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) dedupExactTriageDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.dedup-exact-triage",
		Preview:         sdk.PreviewSpec{Params: dedupExactTriageParams{}},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Dedup exact-pending triage (dry-run / apply)",
		Description:     "Classifies all pending exact-layer dedup candidates into 5 populations (genuine/stub/fragment/title_leak/unknown) and reports counts. Dry-run by default — no candidates are deleted. With apply=true, dismisses every purgeable candidate (stub/title_leak) via a status update; genuine/fragment/unknown candidates are never touched.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.dedup-exact-triage",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runDedupExactTriage,
	}
}

// runDedupExactTriage is the v2 shell around runDedupExactTriageCore (rule R2 item 2).
func (p *Plugin) runDedupExactTriage(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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
