// file: internal/plugins/maintenance/author_purge_empty_head_test.go
// guid: 502a7314-ed3b-4441-99a6-ad3989b915d0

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

func (p *Plugin) purgeEmptyAuthorsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.purge-empty-authors",
		Preview: previewtest.PreviewSpec{Params: purgeEmptyAuthorsParams{}},
		// 2h, not 30m. Each delete sweeps the whole book_authors junction (see
		// the loop below), measured on production on 2026-09-12 at about one
		// delete per second; a 3,958-author apply hit a 30m timeout after 1,742
		// deletes. Every delete is journaled first and the loop checks ctx
		// between items, so a timeout leaves consistent state -- but it strands
		// the rest of the run. Use `limit` to size a run below this bound.
		Timeout: 2 * time.Hour,
		Run:     p.runPurgeEmptyAuthors,
	}
}

func (p *Plugin) runPurgeEmptyAuthors(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
