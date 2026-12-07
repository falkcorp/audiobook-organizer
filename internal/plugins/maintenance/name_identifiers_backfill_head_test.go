// file: internal/plugins/maintenance/name_identifiers_backfill_head_test.go
// version: 1.0.0
// guid: b6618a92-9a31-422f-8135-3b27b5a04394
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/opreport"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// nameIdentHeadParams is HEAD's whole params shape: the mode switches beside the
// run's own params, for the def's Preview declaration.
type nameIdentHeadParams struct {
	opmode.DryRunParams
	nameIdentifiersBackfillParams
}

func (p *Plugin) nameIdentifiersBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:           nameIdentifiersBackfillID,
		Preview:      sdk.PreviewSpec{Params: nameIdentHeadParams{}},
		Liveness:     sdk.LivenessRunItems,
		Plugin:       "maintenance",
		DisplayName:  "Backfill identifiers read from file and folder names",
		Description:  nameIdentifiersBackfillHelp,
		ResumePolicy: sdk.ResumeDrop,
		// A restart has nothing to resume: the live path takes explicit ids and
		// fills only empty fields, so running the same ids again changes nothing.
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  nameIdentifiersBackfillID,
		Writes:          []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		ProgressTimeout: 10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runNameIdentifiersBackfill,
	}
}

func (p *Plugin) runNameIdentifiersBackfill(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	var params nameIdentifiersBackfillParams
	var mode opmode.DryRunParams
	if len(rawParams) > 0 && string(rawParams) != "null" {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", nameIdentifiersBackfillID, err)
		}
		if err := json.Unmarshal(rawParams, &mode); err != nil {
			return fmt.Errorf("%s: decode params: %w", nameIdentifiersBackfillID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(nameIdentifiersBackfillID, mode.DryRun, mode.DryRunCamel)
	if err != nil {
		return err
	}
	env := nameIdentEnv{reads: store, tags: p.deps.BookTagReader(), items: nameIdentHeadItems(reporter), workers: params.Workers}
	if !dryRun {
		// Resolved with AsCapability because the store is not Store (it may be
		// wrapped by a decorator that hides capabilities). A store without it is
		// refused, never written with ModifyBook: that would stamp UpdatedAt and
		// bring back the batch-save rewrite this write exists to avoid.
		w, ok := database.AsCapability[database.BookModifierPreservingUpdatedAt](store)
		if !ok {
			return fmt.Errorf("%s: the store cannot write a book without stamping UpdatedAt (no ModifyBookPreservingUpdatedAt); refusing a live run", nameIdentifiersBackfillID)
		}
		env.writer = w
	}
	res, err := nameIdentifiersBackfillCore(ctx, params, dryRun, env)
	if serr := opreport.ReporterSetResult(reporter, res); serr != nil {
		reporter.Logger().Warn("name-identifiers-backfill: could not persist result data", "err", serr)
	}
	return err
}

// nameIdentHeadItems is HEAD's pool: registry.RunItems over the chunks with the
// worker count the parallelism names, in Collect mode, with the counter label.
func nameIdentHeadItems(rep sdk.Reporter) nameIdentPool {
	return func(ctx context.Context, par tasks.Parallelism, chunks [][]database.BookCore, o t6g7ItemsOptions, fn func(ctx context.Context, chunk []database.BookCore) error) error {
		mode := taskkit.ErrModeFail
		if o.Collect {
			mode = taskkit.ErrModeCollect
		}
		return taskkit.RunItems(ctx, rep, chunks, fn, taskkit.ItemsOptions{
			Concurrency:   par.Workers(),
			ErrMode:       mode,
			ProgressTotal: o.ProgressTotal,
			Label:         o.Label,
		})
	}
}
