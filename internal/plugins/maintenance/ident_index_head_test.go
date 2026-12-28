// file: internal/plugins/maintenance/ident_index_head_test.go
// guid: fb22a898-e72a-4e70-99b9-738f0f8314f9

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) identIndexRebuildDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      database.IdentIndexRebuildOpID,
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runIdentIndexRebuild,
	}
}

// runIdentIndexRebuild is the v2 shell around runIdentIndexRebuildCore (rule R2
// item 2).
func (p *Plugin) runIdentIndexRebuild(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params opmode.DryRunParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(database.IdentIndexRebuildOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	r, ok := database.AsCapability[identIndexRebuilder](store)
	if !ok {
		return fmt.Errorf("cannot run: store is %T, which has no identification index "+
			"(and no store in its decorator chain does)", store)
	}
	_, err = p.runIdentIndexRebuildCore(ctx, struct{}{}, identIndexEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps, ident: r}, headT6G4Writer{store: store, ident: r}),
	})
	return err
}
