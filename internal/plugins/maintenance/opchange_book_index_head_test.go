// file: internal/plugins/maintenance/opchange_book_index_head_test.go
// version: 1.0.0
// guid: c1227aa2-77e5-4873-9ef7-99cbbc9550b4
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// opChangeBookIndexParams: dry_run/dryRun as every preview-default op, plus
// ensure (the boot mode).
type opChangeBookIndexParams struct {
	opmode.DryRunParams
	Ensure bool `json:"ensure,omitempty"`
}

// opChangeBookIndexStartCheck refuses ensure=true at start: a preview or live
// start always carries dry_run, and Run refuses ensure beside dry_run, so the
// run could only fail. ensure is the boot path, enqueued by the server itself.
func opChangeBookIndexStartCheck(params map[string]json.RawMessage, _ bool) error {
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
			"send dry_run alone (preview) or dry_run=false (rebuild)", opChangeBookIndexRebuildID)
	}
	return nil
}

func (p *Plugin) opChangeBookIndexRebuildDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          opChangeBookIndexRebuildID,
		Preview:     sdk.PreviewSpec{Params: opChangeBookIndexParams{}, StartCheck: opChangeBookIndexStartCheck},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Operation-journal by-book index rebuild",
		Description: opChangeBookIndexHelp,
		// ResumeRestart, not ResumeDrop: the registry honours
		// ErrContinueInPlace only for a def that resumes in place, and the ensure
		// yields with one (a verify too big for one Timeout). Every mode is
		// idempotent and keeps its resume point in the STORE (the backfill and
		// verify cursors), so a restart or a yield needs no registry checkpoint.
		// A forced rebuild (dry_run=false) interrupted by a restart starts over
		// from the first row, as an operator's re-run would; the boot ensure
		// resumes the cursor it left. Because the cursors are the store's, Run
		// never calls reporter.Checkpoint at HEAD (env.Checkpoint is nil there; only
		// the native shell sets it, to write the marker its yield needs). The
		// internal/arch guard is a static scan, so it sees that one call site.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.opchange-book-index",
		Cancellable:     true,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runOpChangeBookIndexRebuild,
	}
}

func (p *Plugin) runOpChangeBookIndexRebuild(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params opChangeBookIndexParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("decode params: %w", err)
		}
	}
	if params.Ensure && (params.DryRun != nil || params.DryRunCamel != nil) {
		// ensure is its own write mode; dry_run beside it is either a
		// contradiction (true) or names a different write (false: rebuild).
		return fmt.Errorf("%s: ensure=true cannot be combined with dry_run; send one of {\"ensure\": true} "+
			"(verify, rebuild if needed) or {\"dry_run\": false} (forced rebuild)", opChangeBookIndexRebuildID)
	}
	dryRun, err := opmode.ResolveDryRun(opChangeBookIndexRebuildID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := opChangeBookIndexEnv{
		t6g6Env:         t6g6HeadEnv(reporter, !dryRun),
		ContinueInPlace: opsregistry.ErrContinueInPlace,
	}
	// A nil OpsStore leaves env.Store nil (a typed-nil adapter would hide it), so
	// the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g6HeadStore{OpsStore: store}
		env.Writer = t6g6HeadWriter{deps: p.deps, store: store}
	}
	return opChangeBookIndexCore(ctx, params.Ensure, env)
}
