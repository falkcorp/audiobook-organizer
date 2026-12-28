// file: internal/plugins/maintenance/regroup_shattered_ai_head_test.go
// guid: 06e2a2f8-b91d-4f1b-a755-6d09d83e9fde

// Package maintenance — op maintenance.regroup-shattered-ai (PR-B1).
//
// The FIRST producer into the universal review queue (PR-A1). It enumerates the
// whole library, groups the thousands of single-file "books" left by the broken
// iTunes import (one track = one book) by their book folder, classifies each
// folder's shape with a deterministic regex tier (NO AI — that's a deferred
// fast-follow), and writes ONE review-queue HOLD per candidate folder.
//
// It NEVER changes a book or a book file (locked decision #5). Even confident
// multi-disc collapses are written as `pending` holds, never auto-applied — the
// apply path (CombineBooks/version-group writes) is PR-B2. The only writes this op
// makes are review-queue rows: UpsertReviewItem, which is idempotent on its stable
// DedupKey so re-running never duplicates a hold or resurfaces a human-decided one,
// and DeleteReviewItemIfPending for superseded PENDING holds. Both happen only when
// dry_run=false: a run that states no mode (the default) is a PREVIEW that computes
// the same candidates and reports what it would upsert and delete, calling neither.
//
// REAL-WORLD YIELD IS UNVERIFIED. The prior tag-anchored heal (fs_regroup_xml.go)
// healed 0 of the ~44,327 shattered records that remain, which means those records
// likely do NOT have the classic `<prefix> - N` chapter shape this classifier's
// chapter branch (and the old regex) recognizes. The broadened branches (flat
// multi-track, disc sets, edition folders) target the other shapes and group on the
// REAL BookFile path rather than the virtual Book.FilePath, but they have only been
// validated against synthetic fixtures. The op is itself the intended acceptance
// gate: a read-only whole-library dry-run on prod is required to confirm the queue
// fills with real holds and the classification kinds are sane before any apply
// toggle is enabled (see docs/plans/2026-07-13-review-queue-and-regroup.md).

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
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) regroupShatteredAIDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.regroup-shattered-ai",
		Preview: previewtest.PreviewSpec{Params: regroupParams{}},
		Timeout: 120 * time.Minute,
		Run:     p.runRegroupShatteredAI,
	}
}

func (p *Plugin) runRegroupShatteredAI(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params := regroupParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.regroup-shattered-ai", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := regroupShatteredAIEnv{t6g6Env: t6g6HeadEnv(reporter, !dryRun)}
	// A nil OpsStore leaves the env's store nil (a typed-nil adapter would hide
	// it), so the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
		// The stale-hold purge needs the conditional delete, a capability the
		// store may lack; a nil Purger is the "lacks it" case.
		if holds, ok := database.AsCapability[reviewHoldStore](store); ok {
			env.Purger = holds
		}
	}
	return regroupShatteredAICore(ctx, params.Limit, dryRun, env)
}
