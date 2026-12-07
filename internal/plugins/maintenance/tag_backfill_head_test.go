// file: internal/plugins/maintenance/tag_backfill_head_test.go
// version: 1.0.0
// guid: f0a86d74-96b0-4e2e-81ef-1cbabb8ff7d5
// last-edited: 2026-12-07

// Package maintenance — op maintenance.tag-backfill.
//
// Lossless tag capture for EXISTING BookFiles. New imports now record every tag
// (Metadata.AllTags -> BookFile.RawTags) and the real track/disc position, but rows
// imported before that change carry nil RawTags and often a positional-only
// TrackNumber. This op reads each file's tags and backfills RawTags (+ Title when
// empty) so the full provenance is recoverable everywhere — the "eventually for
// everything" half of the lossless-capture design. Dry-run by default; reads files
// only and writes DB rows only.
//
// Track/disc guard: a row's positional TrackNumber is usually right, and many
// audiobook rips tag every file "1", "1/1", or repeat numbers. Tag track/disc
// numbers therefore replace the stored ones only when they are distinct across
// EVERY file of the book and either every file or no file carries a disc number
// (see judgeTagPositions); otherwise the op fills RawTags
// (and an empty Title) and leaves the order alone. When a book is accepted, EVERY
// file of it is moved to its tag position, siblings included, so a book is never
// left half in tag numbering and half in positional numbering.

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) tagBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.tag-backfill",
		Preview:         sdk.PreviewSpec{Params: tagBackfillParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Backfill lossless file tags (RawTags + track/disc)",
		Description:     tagBackfillHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.tag-backfill",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         120 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runTagBackfill,
	}
}

func (p *Plugin) runTagBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params tagBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.tag-backfill", params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	env := tagBackfillEnv{t6g7Env: t6g7HeadEnv(reporter, !dryRun)}
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
	}
	return tagBackfillCore(ctx, dryRun, params, env)
}
