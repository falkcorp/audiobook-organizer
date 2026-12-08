// file: internal/plugins/maintenance/booksig_sidecar_migrate_head_test.go
// version: 1.0.0
// guid: acf4450c-0cdd-47ef-8805-91238cf5d456
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// bookSigSidecarMigrateParams controls the migration. DryRun defaults to true:
// callers must explicitly pass dryRun=false to write anything.
type bookSigSidecarMigrateParams struct {
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// Limit caps how many books are examined (0 = the whole library). It exists
	// so the first apply can be a small canary — migrate 100 books, verify the
	// pairing held, then run the rest — rather than an all-or-nothing 67,824-row
	// write. Books are examined in ListBookIDs order, which is stable, so a
	// limited run is a prefix and a later full run picks up where it left off.
	Limit int `json:"limit"`
}

func (p *Plugin) bookSigSidecarMigrateDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              t6g2BookSigSidecarMigrateID,
		Preview:         sdk.PreviewSpec{Params: bookSigSidecarMigrateParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookSigSidecarMigrateTitle,
		Description:     t6g2BookSigSidecarMigrateHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  t6g2BookSigSidecarMigrateID,
		Cancellable:     true,
		// Isolate means out-of-process, and Pebble is single-writer: a child
		// cannot reopen the database. Must stay false.
		Isolate:      false,
		Timeout:      90 * time.Minute,
		Schedule:     nil,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runBookSigSidecarMigrate,
	}
}

func (p *Plugin) runBookSigSidecarMigrate(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params bookSigSidecarMigrateParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(t6g2BookSigSidecarMigrateID, params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env := headT6G2Wire(headT6G2Env(p, reporter), p, store)
	env.Items = headT6G2Items(reporter, runtime.NumCPU())
	_, err = runBookSigSidecarMigrateCore(ctx, params.Limit, dryRun, env)
	return err
}
