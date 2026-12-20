// file: internal/plugins/dedup/drain_stale_head_test.go
// guid: f09fc9e6-374b-46f0-9db1-3d8323e470c7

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

type drainStaleParams struct {
	// Apply, if true, soft-reclassifies would-purge candidates to "stale-drain".
	// Default false (dry-run) — the op only reports counts/samples.
	Apply bool `json:"apply"`
	// Reasons limits the run to these reason buckets (empty: all).
	Reasons []string `json:"reasons,omitempty"`
}
