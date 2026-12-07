// file: internal/plugins/maintenance/book_atpath_index_head_test.go
// version: 1.0.0
// guid: 1c742f27-12a6-4634-a390-677fbc13124a
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) bookAtPathIndexVerifyDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.book-atpath-index-verify",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookAtPathIndexVerifyTitle,
		Description:     t6g2BookAtPathIndexVerifyHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.book-atpath-index",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		// 🔴 READ ONLY. Never requests CapLibraryWrite, which is what makes it
		// safe to run against production at any time, including mid-scan.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runBookAtPathIndexVerify,
	}
}

func (p *Plugin) bookAtPathIndexBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.book-atpath-index-backfill",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookAtPathIndexBackfillTitle,
		Description:     t6g2BookAtPathIndexBackfillHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		// Shares the verify op's key so a verify never reads a half-rebuilt index.
		ConcurrencyKey: "maintenance.book-atpath-index",
		Cancellable:    true,
		Timeout:        30 * time.Minute,
		Capabilities:   []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:            p.runBookAtPathIndexBackfill,
	}
}

func (p *Plugin) runBookAtPathIndexVerify(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := runBookAtPathIndexVerifyCore(ctx, t6g2NoParams{}, headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}

func (p *Plugin) runBookAtPathIndexBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params bookAtPathBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("book-atpath-index-backfill: params: %w", err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := runBookAtPathIndexBackfillCore(ctx, params, headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}
