// file: internal/plugins/maintenance/review_status_index_repair_head_test.go
// guid: 7e53979b-a3fc-4311-9e68-e3286a20db34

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
)

// reviewStatusIndexRepairParams configures the repair.
type reviewStatusIndexRepairParams struct {
	// Apply writes the fix. Default false: scan and report only.
	Apply bool `json:"apply"`
}

func (p *Plugin) reviewStatusIndexRepairDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.review-status-index-repair",
		Preview: previewtest.PreviewSpec{Params: reviewStatusIndexRepairParams{}},
		Timeout: 30 * time.Minute,
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runReviewStatusIndexRepair(ctx, raw, reporter)
		},
	}
}

func (p *Plugin) runReviewStatusIndexRepair(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (p *Plugin) reviewStatusIndexRepairHeadEnv(reporter taskkit.Reporter, live bool) reviewStatusIndexRepairEnv {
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
