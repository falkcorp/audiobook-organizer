// file: internal/plugins/maintenance/authority_build_head_test.go
// version: 1.0.0
// guid: 5d3ef825-249e-42d8-837a-f1fa9122a5c0
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorityBuildDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          authorityBuildOpID,
		Preview:     sdk.PreviewSpec{Params: authorityBuildParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Authority lists: build",
		Description: authorityBuildHelp,
		// ResumeRequeue: a preview rebuild is idempotent and cheap. A live apply cut
		// off part-way is refused on re-run by the plan digest (it hashes each key's
		// prior value), so it fails cleanly and needs a fresh preview, never a double write.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  authorityBuildOpID,
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		// No Schedule: manual trigger only in PR 1.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesRead},
		Run:          p.runAuthorityBuild,
	}
}

func (p *Plugin) runAuthorityBuild(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
	if r, ok := p.deps.OperationQueueStore().(authorityPlanReader); ok {
		env.Plans = func(_ context.Context, id string) (*authorityPlanResult, error) { return loadAuthorityPlan(r, id) }
	}
	out, err := runAuthorityBuildCore(ctx, params, dryRun, env, time.Now())
	if out != nil {
		if serr := registry.ReporterSetResult(reporter, out.Result); serr != nil && err == nil {
			err = fmt.Errorf("%s: store result: %w", authorityBuildOpID, serr)
		}
	}
	return err
}

// authorityPlanReader reads a stored op row (database.Store has it; the
// production queue store is the full store).
type authorityPlanReader interface {
	GetOperationV2(id string) (*database.OperationV2Row, error)
}

// loadAuthorityPlan reads a completed authority-build dry run's result.
func loadAuthorityPlan(r authorityPlanReader, id string) (*authorityPlanResult, error) {
	row, err := r.GetOperationV2(id)
	if err != nil {
		return nil, fmt.Errorf("%s: read plan op %s: %w", authorityBuildOpID, id, err)
	}
	switch {
	case row == nil:
		return nil, fmt.Errorf("%s: plan op %s not found", authorityBuildOpID, id)
	case row.DefID != authorityBuildOpID:
		return nil, fmt.Errorf("%s: op %s is %s, not an authority-build dry run", authorityBuildOpID, id, row.DefID)
	case row.Status != "completed" || row.ResultData == nil:
		return nil, fmt.Errorf("%s: plan op %s is %s, not a completed dry run", authorityBuildOpID, id, row.Status)
	}
	var plan authorityPlanResult
	if err := json.Unmarshal([]byte(*row.ResultData), &plan); err != nil {
		return nil, fmt.Errorf("%s: decode plan %s: %w", authorityBuildOpID, id, err)
	}
	if !plan.DryRun || plan.Digest == "" {
		return nil, fmt.Errorf("%s: op %s is not a dry run with a plan", authorityBuildOpID, id)
	}
	return &plan, nil
}
