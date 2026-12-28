// file: internal/plugins/maintenance/auto_match_transcribed_head_test.go
// guid: 7bf29e31-3798-409c-a1d6-189a2c456d06

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) autoMatchTranscribedDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.auto-match-transcribed",
		Preview: previewtest.PreviewSpec{Params: autoMatchTranscribedParams{}},
		Timeout: 12 * time.Hour,
		Run:     p.runAutoMatchTranscribed,
	}
}

func (p *Plugin) runAutoMatchTranscribed(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	if !p.deps.HasMetadataFetchService() {
		return fmt.Errorf("metadata fetch service not initialized; cannot run auto-match-transcribed")
	}

	var params autoMatchTranscribedParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.auto-match-transcribed: decode params: %w", err)
		}
	}

	// Default dry_run to true — safety first. Both spellings, disagreement refused.
	dryRun, err := opmode.ResolveDryRun("maintenance.auto-match-transcribed", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}

	env := autoMatchTranscribedEnv{
		t6g1Env: t6g1HeadEnv(reporter, !dryRun),
		Store:   store,
		// The owner-manual check's readers; the series reader is the run's own
		// index, built in the core. Tags come from their own accessor.
		ManualOnly:     applygate.ManualOnlyReaders{Files: store, Authors: store, Tags: p.deps.BookTagReader()},
		Items:          t6g1HeadItems(reporter),
		Runners:        p.deps,
		HasService:     p.deps.HasMetadataFetchService,
		SaveCheckpoint: func(state any) error { return reporter.Checkpoint(state) },
	}
	return autoMatchTranscribedCore(ctx, params, env)
}
