// file: internal/plugins/dedup/drain_stale.go
// guid: a6103a90-d68c-4db5-ace4-e2a9fb2a51e1

// Package dedup — op dedup.drain-stale (DEDUP-1 / CONS-16 / CONS-17).
//
// Wraps Engine.DrainStaleCandidates as a UOS operation. Re-evaluates pending
// exact-layer dedup candidates that were emitted before the duration-ms
// (CONS-16) and multi-file title-leak (CONS-17) importer bugs were fixed,
// against today's emission gates, and reports counts/samples by rejection
// reason.
//
// Dry-run by default. Pass {"apply":true} to soft-reclassify would-purge rows
// to "stale-drain" (never a hard delete). The apply path is gated behind a
// versioned Settings done-flag (dedup_stale_drain_v4_done) so a second apply
// run after completion is a safe no-op — the M0 purge_legacy_fp precedent.
// (v1 -> v2, INIT-2 T3: DrainStaleCandidates' gate chain gained a
// non_primary_version twin so it now mirrors upsertExactCandidate
// gate-for-gate; the flag bumped so a prior v1 "done" state never blocks the
// re-run needed to apply the corrected criteria.)
//
// DATA-LOSS GATE: this op ships the tool only. Running apply=true against
// production requires a separate, explicit owner greenlight after the dry-run
// counts/samples have been reviewed (TODO.md CONS-10).
package dedup

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// drainStaleDoneFlag is the versioned Settings key that prevents re-running the
// apply path after it has completed once. Bump to v3 if the drain criteria ever
// change again and a re-run is required.
//
// v1 -> v2 (INIT-2 T3, 2026-07-11): DrainStaleCandidates gained a
// non_primary_version gate twin (drain-gate parity with upsertExactCandidate)
// — bumped so a v1 "done" apply does not silently block the re-run needed to
// apply the corrected criteria against the ~387k backlog.
//
// v2 -> v3 (2026-09-27): the placeholder_title reason — pending exact pairs
// whose only evidence is a placeholder title ("Unknown Title", "read by
// narrator") or a title shared under placeholder authors, which the title
// rules no longer emit. Bumped so a v2 "done" apply cannot no-op the run that
// clears them.
//
// v3 -> v4 (2026-12-20): the whole-book reasons (retired_book, fragment,
// duration_title_loose, runtime_gap) and the shared-file exemption from
// part_vs_whole. Bumped so a v3 "done" apply cannot no-op the run that
// clears them.
const drainStaleDoneFlag = "dedup_stale_drain_v4_done"

// drainStaleCheckpointID is the stable checkpoint key for the op's resumable
// scan. A constant is safe because ConcurrencyKey serialises runs, so no two
// drain-stale runs ever checkpoint concurrently.
const drainStaleCheckpointID = "dedup.drain-stale"

// drainStaleKind is rule R3's native kind for dedup.drain-stale.
const drainStaleKind = tasks.Kind("books.dedup.drain-stale")

// drainStaleEngine is the one engine call the core makes. The engine checkpoints
// its apply scan under the constant drainStaleCheckpointID (not the run id).
type drainStaleEngine interface {
	DrainStaleCandidates(ctx context.Context, opID string, apply bool, reasons []string, progress dedupengine.DrainStaleProgressFunc) (*dedupengine.DrainStaleResult, error)
}

// drainStaleStore is the read of the versioned done-flag.
type drainStaleStore interface {
	GetSetting(key string) (*database.Setting, error)
}

// drainStaleWriter is the one write the core makes: the done-flag.
type drainStaleWriter interface {
	SetSetting(key, value, typ string) error
}

// drainStaleEnv is what the core takes from its shell. Live is HEAD's apply; a
// dry run reads no flag and never calls Writer, which may then be nil.
type drainStaleEnv struct {
	kindEnv
	Engine drainStaleEngine
	Store  drainStaleStore
	Writer drainStaleWriter
	// Reasons, when non-empty, limits the run to pairs rejected under these
	// reasons (dedupengine.DrainStaleReasons). A filtered apply never sets
	// the done-flag: the reasons it left out still need their own run.
	Reasons []string
}

// drainStaleNativeParams is the native kind's input. Preview/live comes from
// the run mode, not a key.
type drainStaleNativeParams struct {
	Reasons []string `json:"reasons,omitempty"`
}

// drainStaleResult is the native run's result.
type drainStaleResult struct {
	AlreadyDone  bool           `json:"already_done,omitempty"`
	Inspected    int            `json:"inspected"`
	WouldPurge   int            `json:"would_purge"`
	Kept         int            `json:"kept"`
	LookupErrors int            `json:"lookup_errors"`
	ReasonCounts map[string]int `json:"reason_counts,omitempty"`
	// Excluded is would-purge pairs the reason filter left pending, by reason.
	Excluded map[string]int `json:"excluded,omitempty"`
	Reasons  []string       `json:"reasons,omitempty"`
	FlagSet  bool           `json:"flag_set"`
}

// isDrainFlagSet is the done-flag read (HEAD read it through isFlagSetStore).
func isDrainFlagSet(st drainStaleStore, key string) (bool, error) {
	setting, err := st.GetSetting(key)
	if err != nil {
		return false, err
	}
	return setting != nil && setting.Value == "true", nil
}

// drainStaleCore is the body of runDrainStale, shared by both shells. The scan
// and its worker pool live in the engine.
func drainStaleCore(ctx context.Context, env drainStaleEnv) (drainStaleResult, error) {
	env.Logger.Info("dedup.drain-stale start", "apply", env.Live, "reasons", env.Reasons)

	// Guard: skip the apply path if it has already completed once.
	if env.Live {
		if done, err := isDrainFlagSet(env.Store, drainStaleDoneFlag); err != nil {
			env.Logger.Warn("drain-stale: flag check error (proceeding)", "error", err)
		} else if done {
			env.Logger.Info("drain-stale: already completed; skipping (flag set)", "flag", drainStaleDoneFlag)
			env.Progress(1, 1, "Already completed (flag set); nothing to do.")
			return drainStaleResult{AlreadyDone: true}, nil
		}
	}

	env.Progress(0, 1, "Counting pending exact candidates…")

	result, err := env.Engine.DrainStaleCandidates(ctx, drainStaleCheckpointID, env.Live, env.Reasons,
		func(done, total int, message string) {
			env.Progress(done, total, message)
		})
	if err != nil {
		return drainStaleResult{}, fmt.Errorf("drain-stale: %w", err)
	}

	// Log the full reason breakdown (deterministic order) plus totals.
	reasons := make([]string, 0, len(result.ReasonCounts))
	for r := range result.ReasonCounts {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		env.Logger.Info("drain-stale: reason breakdown", "reason", r, "count", result.ReasonCounts[r])
	}
	env.Logger.Info("drain-stale: scan complete",
		"inspected", result.Inspected,
		"would_purge", result.WouldPurge,
		"kept", result.Kept,
		"lookup_errors", result.LookupErrors,
		"apply", env.Live)

	out := drainStaleResult{Inspected: result.Inspected, WouldPurge: result.WouldPurge, Kept: result.Kept,
		LookupErrors: result.LookupErrors, ReasonCounts: result.ReasonCounts,
		Excluded: result.Excluded, Reasons: env.Reasons}
	summary := fmt.Sprintf("inspected=%d would_purge=%d kept=%d lookup_errors=%d reasons=%s",
		result.Inspected, result.WouldPurge, result.Kept, result.LookupErrors, formatReasonCounts(result.ReasonCounts, reasons))
	if len(result.Excluded) > 0 {
		excluded := make([]string, 0, len(result.Excluded))
		for r := range result.Excluded {
			excluded = append(excluded, r)
		}
		sort.Strings(excluded)
		summary += " left_pending_by_filter=" + formatReasonCounts(result.Excluded, excluded)
	}

	if !env.Live {
		env.Progress(1, 1, fmt.Sprintf(
			"Dry-run — %d candidate(s) would be reclassified stale-drain. %s. Review counts/samples, then pass apply=true (owner greenlight required).",
			result.WouldPurge, summary))
		env.Logger.Info("drain-stale: dry-run only; nothing written", "would_purge", result.WouldPurge)
		return out, nil
	}

	// Pairs kept because a book/file read FAILED were never evaluated. Setting
	// the done-flag would make every later apply a no-op and strand them
	// pending, so leave it unset: a re-run re-scans (phase 1 is read-only).
	if result.LookupErrors > 0 {
		env.Logger.Warn("drain-stale: not setting done flag; some pairs were kept on read errors and need a re-run",
			"flag", drainStaleDoneFlag, "lookup_errors", result.LookupErrors)
		env.Progress(1, 1, fmt.Sprintf(
			"Applied — %d candidate(s) reclassified stale-drain, but %d pair(s) were kept on book read errors; done flag NOT set, re-run apply to cover them. %s",
			result.WouldPurge, result.LookupErrors, summary))
		return out, nil
	}

	// A filtered apply cleared only some reasons; the flag would block the
	// run that clears the rest.
	if len(env.Reasons) > 0 {
		env.Logger.Info("drain-stale: filtered apply; done flag not set", "reasons", env.Reasons)
		env.Progress(1, 1, fmt.Sprintf("Complete (filtered) — %d candidate(s) reclassified stale-drain. %s", result.WouldPurge, summary))
		return out, nil
	}

	// Apply completed — set the versioned done-flag so a second apply is a no-op.
	if err := env.Writer.SetSetting(drainStaleDoneFlag, "true", "bool"); err != nil {
		env.Logger.Warn("drain-stale: could not set done flag", "flag", drainStaleDoneFlag, "error", err)
	} else {
		out.FlagSet = true
		env.Logger.Info("drain-stale: set done flag", "flag", drainStaleDoneFlag)
	}

	env.Progress(1, 1, fmt.Sprintf("Complete — %d candidate(s) reclassified stale-drain. %s", result.WouldPurge, summary))
	return out, nil
}

// formatReasonCounts renders the reason buckets in the given (sorted) order as a
// compact "reason=count" string for the progress summary.
func formatReasonCounts(counts map[string]int, order []string) string {
	if len(order) == 0 {
		return "none"
	}
	var s strings.Builder
	for i, r := range order {
		if i > 0 {
			s.WriteString(" ")
		}
		s.WriteString(fmt.Sprintf("%s=%d", r, counts[r]))
	}
	return s.String()
}
