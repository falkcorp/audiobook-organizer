// file: internal/plugins/maintenance/book_atpath_index_head_test.go
// guid: 1c742f27-12a6-4634-a390-677fbc13124a

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) bookAtPathIndexVerifyDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.book-atpath-index-verify",
		Timeout: 30 * time.Minute,
		Run:     p.runBookAtPathIndexVerify,
	}
}

func (p *Plugin) bookAtPathIndexBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.book-atpath-index-backfill",
		Timeout: 30 * time.Minute,
		Run:     p.runBookAtPathIndexBackfill,
	}
}

func (p *Plugin) runBookAtPathIndexVerify(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := runBookAtPathIndexVerifyCore(ctx, t6g2NoParams{}, headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}

func (p *Plugin) runBookAtPathIndexBackfill(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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
