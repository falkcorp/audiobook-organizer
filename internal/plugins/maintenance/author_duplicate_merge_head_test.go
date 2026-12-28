// file: internal/plugins/maintenance/author_duplicate_merge_head_test.go
// guid: d82291e8-774b-488f-9416-4743d94ec513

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

// authorDuplicateMergeParams are the JSON parameters accepted by the op.
type authorDuplicateMergeParams struct {
	// DryRun reports what WOULD be merged without writing it. Defaults to TRUE
	// when absent, exactly as author_conjunction_repair.go does, and for the same
	// reason: a merge DELETES an author row, an author's name lives only in that
	// row, and there is no undo handler that puts it back. The default has to be
	// the harmless one.
	//
	// There is deliberately no second `apply` knob. Two flags that both mean
	// "write" have a combination that means both at once, and on an op that
	// deletes rows that ambiguity is the whole hazard.
	// dryRun (camelCase) is accepted as an alias; sending both with different
	// values is refused by opmode.ResolveDryRun, never guessed at.
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`

	// Names is the operator's explicit allowlist, matched after
	// util.NormalizeAuthor so an operator does not have to reproduce a row's
	// exact spacing or casing. It is REQUIRED: an empty or absent Names is a
	// no-op that reads nothing and writes nothing. It never means "all".
	Names []string `json:"names,omitempty"`
}

func (p *Plugin) authorDuplicateMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.author-duplicate-merge",
		Preview: previewtest.PreviewSpec{Params: authorDuplicateMergeParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runAuthorDuplicateMerge,
	}
}

func (p *Plugin) runAuthorDuplicateMerge(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params authorDuplicateMergeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.author-duplicate-merge: decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.author-duplicate-merge", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := authorDuplicateMergeEnv{
		t6g1Env:                t6g1HeadEnv(reporter, !dryRun),
		Store:                  t6g1HeadStore{store},
		Writer:                 t6g1HeadWriter{store},
		AcquireStandDown:       p.t6g1HeadStandDown(reporter),
		InvalidateAuthorsCache: p.deps.InvalidateAuthorsCache,
		InvalidateDedupCache:   p.deps.InvalidateDedupCache,
	}
	return authorDuplicateMergeCore(ctx, params.Names, env)
}
