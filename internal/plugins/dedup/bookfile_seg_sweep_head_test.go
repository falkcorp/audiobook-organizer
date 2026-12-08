// file: internal/plugins/dedup/bookfile_seg_sweep_head_test.go
// version: 1.0.0
// guid: eee280fa-c32d-4346-a151-56313fa96839
// last-edited: 2026-12-07

// Package dedup — op dedup.bookfile-seg-drop (T020, SPEC 3 §6 item 2).
//
// Why this op exists: before the whole-file fingerprint migration (T019)
// BookFile rows in Pebble stored up to 7 per-segment AcoustID hashes
// (AcoustIDSeg0..6). Those fields are now deprecated — LSH replaced the
// last consumer — and removing them from stored values saves ~200–400 MB of
// Pebble disk space and reduces deserialization cost on every file read.
//
// This op iterates every primary book_file: row in Pebble, identifies rows
// that still carry any AcoustIDSeg0..6 value using byte-needle fast-skip,
// rewrites those rows without the segment fields, and removes the
// corresponding book_file_acoustid: secondary index entries.
//
// The op defaults to dry-run (reports counts without writing). Pass
// {"apply":true} to commit rewrites. A versioned flag
// `bookfile_seg_drop_v1_done` is written only when apply=true completes
// successfully, preventing redundant re-runs.
//
// Resumability: re-running after a partial apply is safe — rewritten rows
// carry no seg needles and are fast-skipped. The flag is advisory; omitting
// it (or bumping to v2) forces a full re-scan that no-ops on clean rows.

package dedup

import (
	"context"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// bookfileSegDropParams are the JSON parameters accepted by the op.
type bookfileSegDropParams struct {
	// Apply, if true, rewrites rows and sets the completion flag.
	// Default false (dry-run) — the op only counts and reports.
	Apply bool `json:"apply"`
}

// headBookfileSegDrop is HEAD's store for the core: the capability the sweep
// lives on, as both the read store (dry) and the writer (live).
type headBookfileSegDrop struct{ s BookfileSegDropStore }

func (h headBookfileSegDrop) SweepBookFileSegDropDry(ctx context.Context, batchSize int, progress func(rewrite, total int)) (database.SweepBookFileSegDropResult, error) {
	return h.s.SweepBookFileSegDrop(ctx, true, batchSize, progress)
}
func (h headBookfileSegDrop) SweepBookFileSegDrop(ctx context.Context, batchSize int, progress func(rewrite, total int)) (database.SweepBookFileSegDropResult, error) {
	return h.s.SweepBookFileSegDrop(ctx, false, batchSize, progress)
}
func (h headBookfileSegDrop) GetSetting(key string) (*database.Setting, error) {
	return h.s.GetSetting(key)
}
func (h headBookfileSegDrop) SetSetting(key, value, dataType string, internal bool) error {
	return h.s.SetSetting(key, value, dataType, internal)
}
