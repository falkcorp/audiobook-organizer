// file: internal/plugins/dedup/drain_stale.go
// version: 1.5.1
// guid: a6103a90-d68c-4db5-ace4-e2a9fb2a51e1
// last-edited: 2026-11-18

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
// versioned Settings done-flag (dedup_stale_drain_v3_done) so a second apply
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
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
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
const drainStaleDoneFlag = "dedup_stale_drain_v3_done"

// drainStaleCheckpointID is the stable checkpoint key for the op's resumable
// scan. A constant is safe because ConcurrencyKey serialises runs, so no two
// drain-stale runs ever checkpoint concurrently.
const drainStaleCheckpointID = "dedup.drain-stale"

type drainStaleParams struct {
	// Apply, if true, soft-reclassifies would-purge candidates to "stale-drain".
	// Default false (dry-run) — the op only reports counts/samples.
	Apply bool `json:"apply"`
}

func (p *Plugin) drainStaleDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "dedup.drain-stale",
		Preview:     sdk.PreviewSpec{Params: drainStaleParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "dedup",
		DisplayName: "Drain stale exact candidates",
		Description: "Re-evaluates pending exact-layer dedup candidates against today's emission " +
			"gates (CONS-16 duration-ms, CONS-17 title-leak, and pairs resting only on a placeholder " +
			"title such as \"Unknown Title\" or \"read by narrator\"), and reports counts/samples by " +
			"rejection reason. Dry-run by default; pass apply=true " +
			"to soft-reclassify would-purge rows to stale-drain. Idempotent: a versioned flag prevents " +
			"re-running after apply.",
		// Requeue since 2026-12-07: a restart re-runs it from the start (audited
		// safe to re-run: idempotent or skips finished items), like its native kind.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "dedup.drain-stale",
		Cancellable:     true,
		Timeout:         60 * time.Minute,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
		},
		Run: p.runDrainStale,
	}
}

// drainStaleKind is rule R3's native kind for dedup.drain-stale.
const drainStaleKind = tasks.Kind("books.dedup.drain-stale")

// drainStaleEngine is the one engine call the core makes. The engine checkpoints
// its apply scan under the constant drainStaleCheckpointID (not the run id).
type drainStaleEngine interface {
	DrainStaleCandidates(ctx context.Context, opID string, apply bool, progress dedupengine.DrainStaleProgressFunc) (*dedupengine.DrainStaleResult, error)
}

// drainStaleStore is the read of the versioned done-flag.
type drainStaleStore interface {
	GetSetting(key string) (*database.Setting, error)
}

// drainStaleWriter is the one write the core makes: the done-flag.
type drainStaleWriter interface {
	SetSetting(key, value, typ string, secret bool) error
}

// drainStaleEnv is what the core takes from its shell. Live is HEAD's apply; a
// dry run reads no flag and never calls Writer, which may then be nil.
type drainStaleEnv struct {
	kindEnv
	Engine drainStaleEngine
	Store  drainStaleStore
	Writer drainStaleWriter
}

// drainStaleResult is the native run's result.
type drainStaleResult struct {
	AlreadyDone  bool           `json:"already_done,omitempty"`
	Inspected    int            `json:"inspected"`
	WouldPurge   int            `json:"would_purge"`
	Kept         int            `json:"kept"`
	LookupErrors int            `json:"lookup_errors"`
	ReasonCounts map[string]int `json:"reason_counts,omitempty"`
	FlagSet      bool           `json:"flag_set"`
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
	env.Logger.Info("dedup.drain-stale start", "apply", env.Live)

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

	result, err := env.Engine.DrainStaleCandidates(ctx, drainStaleCheckpointID, env.Live,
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
		LookupErrors: result.LookupErrors, ReasonCounts: result.ReasonCounts}
	summary := fmt.Sprintf("inspected=%d would_purge=%d kept=%d lookup_errors=%d reasons=%s",
		result.Inspected, result.WouldPurge, result.Kept, result.LookupErrors, formatReasonCounts(result.ReasonCounts, reasons))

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

	// Apply completed — set the versioned done-flag so a second apply is a no-op.
	if err := env.Writer.SetSetting(drainStaleDoneFlag, "true", "bool", false); err != nil {
		env.Logger.Warn("drain-stale: could not set done flag", "flag", drainStaleDoneFlag, "error", err)
	} else {
		out.FlagSet = true
		env.Logger.Info("drain-stale: set done flag", "flag", drainStaleDoneFlag)
	}

	env.Progress(1, 1, fmt.Sprintf("Complete — %d candidate(s) reclassified stale-drain. %s", result.WouldPurge, summary))
	return out, nil
}

// runDrainStale is the v2 shell: HEAD's Run over drainStaleCore.
func (p *Plugin) runDrainStale(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params drainStaleParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := drainStaleCore(ctx, drainStaleEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Engine:  p.engine,
		Store:   headScoringReads{store: p.store, emb: p.embeddingStore},
		Writer:  headScoringWriter{store: p.store},
	})
	return err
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
