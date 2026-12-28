// file: internal/plugins/maintenance/opchange_book_index_head_test.go
// guid: c1227aa2-77e5-4873-9ef7-99cbbc9550b4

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

func (p *Plugin) opChangeBookIndexRebuildDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      opChangeBookIndexRebuildID,
		Preview: previewtest.PreviewSpec{Params: opChangeBookIndexParams{}, StartCheck: opChangeBookIndexStartCheck},
		Timeout: 60 * time.Minute,
		Run:     p.runOpChangeBookIndexRebuild,
	}
}

func (p *Plugin) runOpChangeBookIndexRebuild(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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
		ContinueInPlace: headops.ErrContinueInPlace,
	}
	// A nil OpsStore leaves env.Store nil (a typed-nil adapter would hide it), so
	// the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g6HeadStore{OpsStore: store}
		env.Writer = t6g6HeadWriter{deps: p.deps, store: store}
	}
	return opChangeBookIndexCore(ctx, params.Ensure, env)
}
