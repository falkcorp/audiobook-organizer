// file: internal/plugins/maintenance/narrator_purge_empty_head_test.go
// guid: 6d8eb4a1-36e8-47de-8e63-0dfcc54ff2b2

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

func (p *Plugin) purgeEmptyNarratorsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.purge-empty-narrators",
		Preview: previewtest.PreviewSpec{Params: purgeEmptyNarratorsParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runPurgeEmptyNarrators,
	}
}

func (p *Plugin) runPurgeEmptyNarrators(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (p *Plugin) purgeEmptyNarrators(ctx context.Context, params purgeEmptyNarratorsParams, reporter taskkit.Reporter) (emptyNarratorReport, error) {
	if p.deps.OpsStore() == nil {
		return emptyNarratorReport{}, fmt.Errorf("database not initialized")
	}
	env := purgeEmptyNarratorsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Lease: p.t6g5HeadLease(reporter)}
	return purgeEmptyNarratorsCore(ctx, params, env)
}
