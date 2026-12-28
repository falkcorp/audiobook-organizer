// file: internal/plugins/maintenance/narrator_purge_empty_head_test.go
// guid: 6d8eb4a1-36e8-47de-8e63-0dfcc54ff2b2

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) purgeEmptyNarratorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.purge-empty-narrators",
		Preview:     sdk.PreviewSpec{Params: purgeEmptyNarratorsParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Purge empty narrators",
		Description: "Deletes narrator rows that no book links to. DRY-RUN BY DEFAULT: pass apply=true " +
			"to delete. Links are counted in every book state (trashed, non-primary, and junction rows " +
			"whose book is gone), and the op refuses to run if that count cannot be computed. By default " +
			"holds back a narrator whose name still appears in some book's narrator text; pass " +
			"require_no_name_match=false to include them. On apply it re-checks each narrator's links " +
			"immediately before deleting it and holds the scan stand-down. limit caps deletions per run. " +
			"Idempotent.",
		// ResumeRequeue, as in purge-empty-authors: a re-run after a restart is cheap
		// and idempotent — deleted narrators drop out of the selection, and each
		// one's links are re-checked immediately before it is deleted.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.purge-empty-narrators",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runPurgeEmptyNarrators,
	}
}

func (p *Plugin) runPurgeEmptyNarrators(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params purgeEmptyNarratorsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := p.purgeEmptyNarrators(ctx, params, reporter)
	return err
}

// purgeEmptyNarrators is the v2 shell: HEAD's "database not initialized" check,
// then the shared core. It returns the report, so tests can assert on what was
// held and why, not only on which rows survived.
func (p *Plugin) purgeEmptyNarrators(ctx context.Context, params purgeEmptyNarratorsParams, reporter sdk.Reporter) (emptyNarratorReport, error) {
	if p.deps.OpsStore() == nil {
		return emptyNarratorReport{}, fmt.Errorf("database not initialized")
	}
	env := purgeEmptyNarratorsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Lease: p.t6g5HeadLease(reporter)}
	return purgeEmptyNarratorsCore(ctx, params, env)
}
