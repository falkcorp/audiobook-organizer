// file: internal/plugins/dedup/quarantine_chapter_artifacts_head_test.go
// version: 1.0.0
// guid: c4920f6d-db5d-43fe-8a82-f73f9edb05b9
// last-edited: 2026-12-07

// Package dedup — op dedup.quarantine-chapter-artifacts.
//
// Drains the candidate explosion at its source: chapter/segment files that the
// scanner imported as STANDALONE books (idents, "Opening Credits", intro tracks)
// with generic titles that collide across hundreds of audiobooks. Those generic
// titles get cross-paired by the exact-title emitter into hundreds of thousands of
// bogus candidates (DEDUP-CANDIDATE-EXPLOSION-2026-06-18).
//
// A book is treated as a chapter artifact when ALL hold:
//   - its normalized title is shared by >= MinTitleCollisions OTHER books
//     (a real book title is not held by 5+ books; "Opening Credits" is held by many);
//   - it is a SINGLE-file book (not a multi-file audiobook);
//   - and either its single file is short (0 < duration < MaxDurationSec), OR it is
//     UNSCANNED (duration unknown — most idents/credits are) AND the title collides
//     with >= MinTitleCollisionsUnscanned books (a higher bar, since duration can't
//     confirm it's a segment). Long single files are never touched.
//
// Never quarantined, in either mode (so dry-run counts match apply):
//   - a book counting as its version group's primary (nil or true) while the
//     group keeps members that are not artifacts and none of those is an
//     explicit primary -- decided per group over the whole artifact set, so
//     two artifact primaries of one group cannot both go;
//   - a book whose own path or file is under the active iTunes library
//     (merge.GuardITunesProtectedLoaded; books/itunes/** is never mutated).
//
// Action is SOFT-delete (MarkedForDeletion) under the per-book lock
// (ModifyBook) — recoverable, not a hard delete. A failed write or an
// unreadable file list is counted and fails the op; it is not only logged.
// Dry-run by default: reports what it WOULD quarantine and writes nothing.
package dedup

type quarantineChapterParams struct {
	Apply              bool `json:"apply"`
	MinTitleCollisions int  `json:"min_title_collisions,omitempty"` // default 5 (scanned short books)
	MaxDurationSec     int  `json:"max_duration_sec,omitempty"`     // default 1200 (20 min)
	// MinTitleCollisionsUnscanned is the (higher) collision bar for UNSCANNED
	// single-file books (duration unknown). Most chapter idents/credits are
	// unscanned mp3 segments, so they MUST be reachable — but a higher bar avoids
	// quarantining a few unscanned copies of a genuine book. Default 10.
	MinTitleCollisionsUnscanned int `json:"min_title_collisions_unscanned,omitempty"`
}
