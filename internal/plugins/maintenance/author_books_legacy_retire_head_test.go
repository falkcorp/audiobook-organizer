// file: internal/plugins/maintenance/author_books_legacy_retire_head_test.go
// guid: 883280e5-1d4d-43b3-a974-c3b2242d494d

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) authorBooksLegacyRetireDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      authorBooksLegacyRetireID,
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runAuthorBooksLegacyRetire,
	}
}

func (p *Plugin) runAuthorBooksLegacyRetire(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params opmode.DryRunParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", authorBooksLegacyRetireID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(authorBooksLegacyRetireID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err = runAuthorBooksLegacyRetireCore(ctx, dryRun, headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}
