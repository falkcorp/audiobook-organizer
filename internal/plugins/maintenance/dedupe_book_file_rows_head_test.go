// file: internal/plugins/maintenance/dedupe_book_file_rows_head_test.go
// guid: d09bf115-f61c-4c7e-9cd6-ff623410de67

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

func (p *Plugin) dedupeBookFileRowsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.dedupe-book-file-rows",
		Preview: previewtest.PreviewSpec{Params: DedupeBookFileRowsParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runDedupeBookFileRows,
	}
}

// runDedupeBookFileRows is the v2 shell around runDedupeBookFileRowsCore (rule R2 item 2).
func (p *Plugin) runDedupeBookFileRows(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params DedupeBookFileRowsParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := p.runDedupeBookFileRowsCore(ctx, params, dedupeBookFileRowsEnv{
		t6g4Base: t6g4HeadBase(reporter, params.Apply,
			headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}
