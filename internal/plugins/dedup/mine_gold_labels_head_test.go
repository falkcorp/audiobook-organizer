// file: internal/plugins/dedup/mine_gold_labels_head_test.go
// version: 1.0.0
// guid: 03ea77fc-d35d-49d8-9cca-bef7d8e1adee
// last-edited: 2026-12-07

// Package dedup — op dedup.mine-gold-labels (dedup tuning dataset, positive miner).
//
// Iterates pending candidates and labels the high-confidence DUPLICATES that the
// rule Classify() does not catch as positives — pairs that share a file hash, an
// AcoustID recording id, or an ASIN/ISBN (with audio on both sides). Each firing
// candidate gets a LabeledExample written with label_source="auto_high_conf" and
// label="true_dup", reusing the candidate's own id (no synthetic rows).
//
// This complements dedup.dataset-backfill (which mines rule-based NEGATIVES) and
// the live human-capture path (merge/dismiss → label_source="human"): together they
// seed the tuning dataset. These auto-mined labels are high precision but NOT human
// gold — the classifier should treat them as weak/strong supervision and validate
// only on human labels.
//
// Dry-run by default: reports counts, writes nothing. apply=true is idempotent
// (UpsertLabeledExample overwrites), so re-running is safe.
package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type mineGoldLabelsParams struct {
	// Apply, if true, writes the mined true_dup labels. Default false (dry-run).
	Apply bool `json:"apply"`
}

// headMineGoldLabels is HEAD's reads and writes for the core: the main store for
// candidates' books and the embedding store for the candidates and the upsert.
type headMineGoldLabels struct {
	emb   *database.EmbeddingStore
	store pluginStore
}

func (h headMineGoldLabels) ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	return h.emb.ListCandidates(f)
}
func (h headMineGoldLabels) GetBookByID(id string) (*database.Book, error) {
	return h.store.GetBookByID(id)
}
func (h headMineGoldLabels) GetBookFiles(id string) ([]database.BookFile, error) {
	return h.store.GetBookFiles(id)
}
func (h headMineGoldLabels) UpsertLabeledExample(ex database.LabeledExample) error {
	return h.emb.UpsertLabeledExample(ex)
}
