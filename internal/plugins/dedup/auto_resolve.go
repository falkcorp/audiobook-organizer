// file: internal/plugins/dedup/auto_resolve.go
// version: 1.3.2
// guid: 3a7c1f08-9d24-4e6b-8b15-2c9f0a5d7e61
// last-edited: 2026-12-07

package dedup

import (
	"context"
	"fmt"

	"github.com/falkcorp/mediacore/tasks"

	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
)

// autoResolveKind is rule R3's native kind for dedup.auto-resolve.
const autoResolveKind = tasks.Kind("books.dedup.auto-resolve")

// autoResolveEngine is the one engine call the core makes.
type autoResolveEngine interface {
	AutoResolveCertain(ctx context.Context, apply bool, maxMerges, sampleCap int, budget dedupengine.AutoResolveCap) (dedupengine.AutoResolveResult, error)
}

// autoResolveNativeParams are the native params: HEAD's Apply is the run's mode.
type autoResolveNativeParams struct {
	MaxMerges int `json:"max_merges"`
	SampleCap int `json:"sample_cap"`
}

// autoResolveEnv is what the core takes from its shell. Live is HEAD's apply=true;
// Enabled is the dedup.auto_resolve_enabled kill switch, read by the shell.
type autoResolveEnv struct {
	kindEnv
	Engine    autoResolveEngine
	MaxMerges int
	SampleCap int
	Enabled   bool
	// Resume is what earlier attempts of this run spent of max_merges, and how
	// to checkpoint more (HEAD: reporter.Checkpoint; native: rc.Checkpoint).
	Resume runcap.Resume
}

// autoResolveResult is the native run's result. Report is the dry run's
// reviewable plan: HEAD stores it through SetResult, a native run returns it.
type autoResolveResult struct {
	DryRun     bool                                 `json:"dry_run"`
	Checked    int                                  `json:"checked"`
	Eligible   int                                  `json:"eligible"`
	Merged     int                                  `json:"merged"`
	SkippedCap int                                  `json:"skipped_cap"`
	Report     *dedupengine.AutoResolveDryRunReport `json:"report,omitempty"`
}

// autoResolveCore is the body of runAutoResolve, shared by both shells.
//
// Concurrency: the pass is one Engine.AutoResolveCertain call whose merge loop
// (internal/dedup/auto_resolve.go) is sequential by design: candidates are
// snapshotted once, a book shared by two CERTAIN pairs would otherwise be
// merged twice, and the max_merges cap is loop-carried. No worker pool exists
// here, so no two workers can touch one book.
func autoResolveCore(ctx context.Context, env autoResolveEnv) (autoResolveResult, error) {
	// Fail fast at the op boundary too (the engine also enforces this) so a
	// misconfigured apply=true request is rejected before any candidate scan.
	if env.Live && !env.Enabled {
		return autoResolveResult{}, fmt.Errorf("auto-resolve apply=true requires dedup.auto_resolve_enabled=true (owner greenlight); refusing")
	}
	mode := "dry-run"
	if env.Live {
		mode = "APPLY"
	}
	env.Progress(0, 1, fmt.Sprintf("Scanning CERTAIN candidates for Tier-1 auto-resolution (%s)…", mode))
	env.Logger.Info("dedup auto-resolve start",
		"apply", env.Live, "max_merges", env.MaxMerges, "sample_cap", env.SampleCap)

	// An apply counts its merges against max_merges over every attempt of the
	// run: a resume after a restart merges only what the cap has left.
	var budget dedupengine.AutoResolveCap
	if env.Live {
		b := env.Resume.Budget(dedupengine.AutoResolveMaxMerges(env.MaxMerges))
		if b.Resumed() {
			env.Logger.Info("dedup auto-resolve resumed: merges already spent against max_merges",
				"spent", b.Prior(), "max_merges", b.Limit())
		}
		budget = b
	}
	res, err := env.Engine.AutoResolveCertain(ctx, env.Live, env.MaxMerges, env.SampleCap, budget)
	if err != nil {
		env.Logger.Error("dedup auto-resolve error", "error", err)
		return autoResolveResult{}, fmt.Errorf("auto-resolve: %w", err)
	}

	env.Progress(1, 1, fmt.Sprintf(
		"Auto-resolve complete (%s) — checked %d, eligible %d, merged %d, skipped(cap) %d",
		mode, res.Checked, res.Eligible, res.Merged, res.SkippedCap))
	env.Logger.Info("dedup auto-resolve complete",
		"dry_run", res.DryRun, "checked", res.Checked, "eligible", res.Eligible,
		"merged", res.Merged, "skipped_cap", res.SkippedCap, "samples", len(res.Samples),
		"plan", len(res.Plan), "plan_truncated", res.PlanTruncated)

	out := autoResolveResult{DryRun: res.DryRun, Checked: res.Checked, Eligible: res.Eligible, Merged: res.Merged, SkippedCap: res.SkippedCap}
	// A dry run's only product is the list of pairs a run would merge, so it is
	// stored as the op result and a failure to store it fails the op. An apply
	// run stores nothing: it already did its work.
	if !env.Live {
		report := dedupengine.NewAutoResolveDryRunReport(res)
		out.Report = &report
		if env.SetResult != nil {
			if err := env.SetResult(report); err != nil {
				return autoResolveResult{}, fmt.Errorf("auto-resolve: store the dry-run plan: %w", err)
			}
		}
	}
	return out, nil
}
