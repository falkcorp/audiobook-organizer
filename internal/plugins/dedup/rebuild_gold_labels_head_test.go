// file: internal/plugins/dedup/rebuild_gold_labels_head_test.go
// version: 1.0.0
// guid: e3f5b088-3b17-40c0-9677-6fccadfe4f20
// last-edited: 2026-12-07

// Package dedup — op dedup.rebuild-gold-labels.
//
// The dedup gold-label store (dedup:label:*) predates the bge-m3 re-embed
// cutover and the CONS-16/17/FRAG candidate-quality fixes. This op wipes and
// regenerates the mechanically-derived portion of the label set — the
// label_source="rule" rows (dataset.Classify) and label_source="auto_high_conf"
// rows (dataset.MineHighConfidenceDup) — against *current* candidate/book/
// embedding state, while never touching label_source="human" rows (real
// merge/dismiss decisions) or unlabeled rows (LabelSource=="", Label=="",
// written by dedup.dataset-backfill for pairs no catcher fired on).
//
// Dry-run by default: for every existing rule/auto_high_conf example, re-derives
// what label it would get today and reports a diff (changed / unchanged /
// newly-unlabelable — candidate gone or the catcher no longer fires) plus a
// pass-through count of human-labeled examples. Pass {"apply":true} to write
// the freshly computed set over the rule/auto_high_conf rows and then delete
// the ones it no longer holds. Human rows are never deleted or modified by
// either mode.
//
// Idempotent: apply computes the same fresh set from current state each run,
// so a second apply run is a stable no-op (same counts, same rows). That holds
// after an interrupt too, because the fresh set is derived from the existing
// rows and is written BEFORE anything is deleted: a run killed part-way leaves
// every row either rewritten or untouched, and a re-run derives the same set.
// (Deleting first, as this op used to, left the rows not yet reinserted gone,
// and a re-run could only rebuild the surviving subset: a permanent loss.)
package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type rebuildGoldLabelsParams struct {
	// Apply, if true, writes the freshly computed set and deletes the
	// rule/auto_high_conf examples it no longer holds. Default false
	// (dry-run/report only).
	Apply bool `json:"apply"`
}

// headRebuildGoldLabels is HEAD's reads and writes for the core: the embedding
// store for labels and candidates and the main store for books.
type headRebuildGoldLabels struct {
	emb   *database.EmbeddingStore
	store pluginStore
}

func (h headRebuildGoldLabels) ListLabeledExamples(f database.LabeledExampleFilter) ([]database.LabeledExample, error) {
	return h.emb.ListLabeledExamples(f)
}
func (h headRebuildGoldLabels) GetCandidateByID(id int64) (*database.DedupCandidate, error) {
	return h.emb.GetCandidateByID(id)
}
func (h headRebuildGoldLabels) GetBookByID(id string) (*database.Book, error) {
	return h.store.GetBookByID(id)
}
func (h headRebuildGoldLabels) GetBookFiles(id string) ([]database.BookFile, error) {
	return h.store.GetBookFiles(id)
}
func (h headRebuildGoldLabels) DeleteLabeledExamplesBySourceExcept(keep map[int64]bool, sources ...string) (int, error) {
	return h.emb.DeleteLabeledExamplesBySourceExcept(keep, sources...)
}
func (h headRebuildGoldLabels) UpsertLabeledExample(ex database.LabeledExample) error {
	return h.emb.UpsertLabeledExample(ex)
}
