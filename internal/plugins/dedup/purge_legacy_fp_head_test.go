// file: internal/plugins/dedup/purge_legacy_fp_head_test.go
// version: 1.0.0
// guid: f04d6bca-c91b-450e-87fd-f902db3ca2d1
// last-edited: 2026-12-07

// Package dedup — op dedup.purge-legacy-fp-candidates (T015, SPEC 1 §8 step 2).
//
// Why this op exists: before whole-file fingerprinting (cutover ~2026-05-12) the
// dedup engine produced ~12,320 exact-layer sim=1.0 candidates by comparing per-
// segment acoustid hashes rather than whole-file hashes. Those candidates are
// false positives — any two files that shared even one fingerprint segment were
// flagged as 100% identical. The whole-file migration made these unreliable, but
// they remain in the candidate store as "pending" and pollute review queues.
//
// This op marks them "stale-fp" (never deletes) after a per-candidate re-check:
// if a genuine whole-file hash equality can be established from current BookFiles,
// the candidate is preserved unchanged. Only candidates with NO recomputable file-
// hash match on either side are marked stale.
//
// Exclusion: the `acoustid` layer (2,591 pending rows from post-cutover May 31)
// represents CURRENT data and must never be touched by this op.
//
// Review-queue-only pairs (dedup/automated_guard.go) are never marked either:
// a manual (human-pinned) candidate, and a same-path pair (two book rows at one
// cleaned file path, dedup.SamePathPair). The same-path check needs the books'
// paths, which the op loads once, in bulk, for the candidates that pass every
// other gate.
//
// The op defaults to dry-run; pass `{"apply":true}` in the params JSON to mark rows.
// A versioned flag `dedup_fp_purge_v1_done` prevents double-runs after completion.

package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// purgeLegacyFPParams are the JSON parameters accepted by the op.
type purgeLegacyFPParams struct {
	// Apply, if true, performs the actual stale-fp marking. Default false
	// (dry-run) — the op only reports counts and logs what it would do.
	Apply bool `json:"apply"`
	// CutoverDate is the exclusive upper bound for CreatedAt. Candidates
	// with CreatedAt >= CutoverDate are considered current data and are not
	// touched. Defaults to purgeLegacyFPDefaultCutover.
	// Format: RFC3339, e.g. "2026-05-12T00:00:00Z".
	CutoverDate string `json:"cutover_date"`
}

// headPurgeLegacyFP is HEAD's reads and writes for the core: the embedding store
// for the candidates and the main store for books, files and the flag.
type headPurgeLegacyFP struct {
	emb   *database.EmbeddingStore
	store pluginStore
}

func (h headPurgeLegacyFP) ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	return h.emb.ListCandidates(f)
}
func (h headPurgeLegacyFP) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return h.store.GetAllBookFilesCore()
}
func (h headPurgeLegacyFP) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return h.store.GetAllBooksCore(limit, offset)
}
func (h headPurgeLegacyFP) GetBookByID(id string) (*database.Book, error) {
	return h.store.GetBookByID(id)
}
func (h headPurgeLegacyFP) GetSetting(key string) (*database.Setting, error) {
	return h.store.GetSetting(key)
}
func (h headPurgeLegacyFP) ReclassifyCandidate(id int64, fromStatus, toStatus string) error {
	return h.emb.ReclassifyCandidate(id, fromStatus, toStatus)
}
func (h headPurgeLegacyFP) SetSetting(key, value, dataType string, internal bool) error {
	return h.store.SetSetting(key, value, dataType, internal)
}
