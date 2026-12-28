// file: internal/plugins/maintenance/metadata_cache_reap_head_test.go
// guid: 6e1a899a-a4c2-46eb-a9a6-ec7aa5499cae

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type metadataCacheReapParams struct {
	// Apply must be explicitly true to delete. Default false = report only.
	Apply bool `json:"apply"`
	// Max bounds deletes per run. <=0 uses metadataCacheReapDefaultMax.
	Max int `json:"max"`
	// ReportPath overrides where the per-row TSV lands.
	ReportPath string `json:"reportPath"`
}

func (p *Plugin) metadataCacheReapDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.metadata-cache-reap",
		Preview:     sdk.PreviewSpec{Params: metadataCacheReapParams{}},
		DisplayName: "Reap metadata cache rows whose book is gone",
		Description: "Deletes metadata_cache rows whose book_id no longer resolves. Cache rows are " +
			"derived and regenerable; no library record is touched. Soft-deleted books still " +
			"resolve and are never reaped. Default dry-run; pass {\"apply\": true} to delete.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.metadata-cache-reap",
		// ResumeRequeue: a delete pass interrupted by a restart re-runs from the
		// start. That is safe and idempotent — a reaped row is gone, so it is simply
		// not selected again, and each book is re-resolved at delete time.
		ResumePolicy: sdk.ResumeRequeue,
		// LivenessRunItems: both phases go through registry.RunItems. The
		// pre-RunItems prologue is a single ListMetadataCacheKeys over ~14k rows,
		// an order of magnitude smaller than the 532k-row sweep that
		// missing-file-repoint does before its first tick, so the silent window
		// fits well inside the 5m default and no explicit ProgressTimeout is set.
		Liveness: sdk.LivenessRunItems,
		// CapLibraryWrite even though no library row is written: the capability
		// set has no cache-specific grant, and a delete op must not be the one
		// that claims read-only. CapLibraryRead covers resolving each book.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runMetadataCacheReap(ctx, raw, reporter)
		},
	}
}

// runMetadataCacheReap is the v2 shell: HEAD's lenient params decode and its
// "database not initialized" checks, then the shared core.
func (p *Plugin) runMetadataCacheReap(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params metadataCacheReapParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("metadata-cache-reap: decode params: %w", err)
		}
	}
	if p.deps.MetadataCacheStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := metadataCacheReapEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Items: t6g5HeadItems(reporter)}
	_, err := runMetadataCacheReapCore(ctx, metadataCacheReapInput{Max: params.Max, ReportPath: params.ReportPath}, env)
	return err
}
