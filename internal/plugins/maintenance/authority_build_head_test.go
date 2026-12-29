// file: internal/plugins/maintenance/authority_build_head_test.go
// guid: 5d3ef825-249e-42d8-837a-f1fa9122a5c0

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) authorityBuildDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      authorityBuildOpID,
		Preview: previewtest.PreviewSpec{Params: authorityBuildParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runAuthorityBuild,
	}
}

func (p *Plugin) runAuthorityBuild(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params authorityBuildParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("%s: invalid params: %w", authorityBuildOpID, err)
	}
	dryRun, err := opmode.ResolveDryRun(authorityBuildOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := authorityBuildEnv{
		t6g1Env: t6g1HeadEnv(reporter, !dryRun),
		Items:   t6g1HeadItems(reporter),
		ApplyParams: func(planOpID string) map[string]any {
			return map[string]any{"dry_run": false, "plan_op_id": planOpID}
		},
	}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store, env.Writer = store, store
	}
	if r, ok := p.deps.(authorityPlanDeps); ok {
		env.Plans = func(_ context.Context, id string) (*authorityPlanResult, error) {
			return loadAuthorityPlan(r.plans, id)
		}
	}
	out, err := runAuthorityBuildCore(ctx, params, dryRun, env, time.Now())
	if out != nil {
		if serr := headops.ReporterSetResult(reporter, out.Result); serr != nil && err == nil {
			err = fmt.Errorf("%s: store result: %w", authorityBuildOpID, serr)
		}
	}
	return err
}

// authorityPlanDeps is fakeDeps with the finished dry runs an apply names.
type authorityPlanDeps struct {
	fakeDeps
	plans map[string]json.RawMessage
}

// loadAuthorityPlan reads a completed authority-build dry run's result.
func loadAuthorityPlan(plans map[string]json.RawMessage, id string) (*authorityPlanResult, error) {
	raw, ok := plans[id]
	if !ok {
		return nil, fmt.Errorf("%s: plan op %s not found", authorityBuildOpID, id)
	}
	var plan authorityPlanResult
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, fmt.Errorf("%s: decode plan %s: %w", authorityBuildOpID, id, err)
	}
	return &plan, nil
}
