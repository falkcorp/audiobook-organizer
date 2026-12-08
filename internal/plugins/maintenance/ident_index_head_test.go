// file: internal/plugins/maintenance/ident_index_head_test.go
// version: 1.0.0
// guid: fb22a898-e72a-4e70-99b9-738f0f8314f9
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) identIndexRebuildDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          database.IdentIndexRebuildOpID,
		Preview:     sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Identification index rebuild",
		Description: "Manual rebuild of the book identification index (ident:state: and ident:by: rows and " +
			"their in-memory counts) that the Library's ident: filter and the review summary's ident_counts " +
			"read. Every boot already builds or reconciles it and retries a failure, so this is the manual " +
			"handle for the same repair. Preview by default: reports the books whose state is wrong, the " +
			"orphan rows and keys, and the counter drift, writes nothing. With dry_run=false it rebuilds; " +
			"ident: queries answer 503 while a from-scratch rebuild runs. Writes ident: rows only, never " +
			"book or metadata cache rows.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.ident-index",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runIdentIndexRebuild,
	}
}

// runIdentIndexRebuild is the v2 shell around runIdentIndexRebuildCore (rule R2
// item 2).
func (p *Plugin) runIdentIndexRebuild(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
