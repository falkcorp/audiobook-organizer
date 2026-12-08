// file: internal/plugins/maintenance/author_purge_empty_head_test.go
// version: 1.0.0
// guid: 502a7314-ed3b-4441-99a6-ad3989b915d0
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) purgeEmptyAuthorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.purge-empty-authors",
		Preview:     sdk.PreviewSpec{Params: purgeEmptyAuthorsParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Purge empty authors",
		Description: purgeEmptyAuthorsHelp,
		// ResumeRequeue: re-running is cheap and idempotent. A deleted author drops
		// out of the selection, and every delete is journaled first and re-checked
		// for zero books right before it runs, so a re-run never deletes a live author.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.purge-empty-authors",
		Cancellable:     true,
		Isolate:         false,
		// 2h, not 30m. Each delete sweeps the whole book_authors junction (see
		// the loop below), measured on production on 2026-09-12 at about one
		// delete per second; a 3,958-author apply hit a 30m timeout after 1,742
		// deletes. Every delete is journaled first and the loop checks ctx
		// between items, so a timeout leaves consistent state -- but it strands
		// the rest of the run. Use `limit` to size a run below this bound.
		Timeout:      2 * time.Hour,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runPurgeEmptyAuthors,
	}
}

func (p *Plugin) runPurgeEmptyAuthors(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params purgeEmptyAuthorsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	env := purgeEmptyAuthorsEnv{
		t6g1Env:          t6g1HeadEnv(reporter, params.Apply),
		Store:            t6g1HeadStore{store},
		Writer:           t6g1HeadWriter{store},
		AcquireStandDown: p.t6g1HeadStandDown(reporter),
	}
	return purgeEmptyAuthorsCore(ctx, params, env)
}
