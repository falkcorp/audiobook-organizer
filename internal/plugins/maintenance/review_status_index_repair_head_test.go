// file: internal/plugins/maintenance/review_status_index_repair_head_test.go
// version: 1.0.0
// guid: 7e53979b-a3fc-4311-9e68-e3286a20db34
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// reviewStatusIndexRepairParams configures the repair.
type reviewStatusIndexRepairParams struct {
	// Apply writes the fix. Default false: scan and report only.
	Apply bool `json:"apply"`
}

func (p *Plugin) reviewStatusIndexRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.review-status-index-repair",
		Preview:         sdk.PreviewSpec{Params: reviewStatusIndexRepairParams{}},
		DisplayName:     "Repair review-queue status index",
		Description:     reviewStatusIndexRepairHelp,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.review-status-index-repair",
		// ResumeRequeue: the whole scan-and-write is one synced batch under the
		// store's review mutex, so an interrupted run left nothing half-written and
		// re-running from scratch is the correct resume.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessManual,
		Cancellable:  true,
		Timeout:      30 * time.Minute,
		// CapLibraryWrite: the index is not a library row, but with apply this
		// writes durable store state and a writing op must not claim read-only.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runReviewStatusIndexRepair(ctx, raw, reporter)
		},
	}
}

func (p *Plugin) runReviewStatusIndexRepair(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params reviewStatusIndexRepairParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("review-status-index-repair: decode params: %w", err)
		}
	}
	env := p.reviewStatusIndexRepairHeadEnv(reporter, params.Apply)
	result, err := reviewStatusIndexRepairCore(ctx, params.Apply, env)
	if err != nil {
		return err
	}
	return reviewStatusIndexRepairReport(env.t6g7Env, result)
}

// reviewStatusIndexHeadStore is HEAD's read: the repairer with apply false.
type reviewStatusIndexHeadStore struct {
	r database.ReviewStatusIndexRepairer
}

func (s reviewStatusIndexHeadStore) ReviewStatusIndexReport() (database.ReviewStatusIndexRepair, error) {
	return s.r.RebuildReviewStatusIndex(false)
}

// reviewStatusIndexRepairHeadEnv is the env of HEAD's shell. A nil reporter (the
// HEAD tests' direct call) leaves the hooks unset: the core does not use them.
func (p *Plugin) reviewStatusIndexRepairHeadEnv(reporter sdk.Reporter, live bool) reviewStatusIndexRepairEnv {
	env := reviewStatusIndexRepairEnv{}
	if reporter != nil {
		env.t6g7Env = t6g7HeadEnv(reporter, live)
	}
	if r := p.deps.ReviewStatusIndexStore(); r != nil {
		env.Store = reviewStatusIndexHeadStore{r: r}
		env.Writer = r
	}
	return env
}
