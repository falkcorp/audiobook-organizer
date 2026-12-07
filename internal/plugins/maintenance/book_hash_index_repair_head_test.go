// file: internal/plugins/maintenance/book_hash_index_repair_head_test.go
// version: 1.0.0
// guid: f27dc410-7151-41b2-9360-0a423d858d19
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// bookHashIndexParams: dry_run/dryRun as every preview-default op, plus ensure
// (the boot mode).
type bookHashIndexParams struct {
	opmode.DryRunParams
	Ensure bool `json:"ensure,omitempty"`
}

// bookHashIndexStartCheck refuses ensure=true at start: a start through the API
// always carries dry_run and Run refuses ensure beside dry_run, so the run could
// only fail. ensure is the boot path, enqueued by the server itself.
func bookHashIndexStartCheck(params map[string]json.RawMessage, _ bool) error {
	raw, ok := params["ensure"]
	if !ok {
		return nil
	}
	var ensure bool
	if err := json.Unmarshal(raw, &ensure); err != nil {
		return fmt.Errorf("ensure must be true or false")
	}
	if ensure {
		return fmt.Errorf("%s: ensure=true is the boot mode and cannot be combined with dry_run, which every start carries; "+
			"send dry_run alone (preview) or dry_run=false (repair)", bookHashIndexRepairID)
	}
	return nil
}

func (p *Plugin) bookHashIndexRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              bookHashIndexRepairID,
		Preview:         sdk.PreviewSpec{Params: bookHashIndexParams{}, StartCheck: bookHashIndexStartCheck},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookHashIndexRepairTitle,
		Description:     t6g2BookHashIndexRepairHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  bookHashIndexRepairID,
		Writes:          []sdk.Resource{sdk.ResBooks},
		Reads:           []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runBookHashIndexRepair,
	}
}

func (p *Plugin) runBookHashIndexRepair(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params bookHashIndexParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", bookHashIndexRepairID, err)
		}
	}
	if params.Ensure && (params.DryRun != nil || params.DryRunCamel != nil) {
		return fmt.Errorf("%s: ensure=true cannot be combined with dry_run; send one of {\"ensure\": true} "+
			"(repair, as boot does) or {\"dry_run\": false} (repair)", bookHashIndexRepairID)
	}
	dryRun, err := opmode.ResolveDryRun(bookHashIndexRepairID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	if params.Ensure {
		dryRun = false
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err = runBookHashIndexRepairCore(ctx, t6g2HashRepairParams{Ensure: params.Ensure, DryRun: dryRun},
		headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}
