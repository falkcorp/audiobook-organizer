// file: internal/plugins/dedup/split_book_scan_head_test.go
// version: 1.0.0
// guid: 8af5079f-a7cd-4f32-9885-5a83ba44d51d
// last-edited: 2026-12-07

package dedup

import (
	"context"

	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// headSplitReads is HEAD's reads for the split-book cores: the detector and the
// merge-time recheck over the plugin's main store.
type headSplitReads struct{ store pluginStore }

func (h headSplitReads) DetectSplitBookCandidates(ctx context.Context, progress func(loaded int)) ([]dedupengine.SplitBookCandidate, error) {
	return dedupengine.DetectSplitBookCandidates(ctx, h.store, progress)
}

func (h headSplitReads) RecheckSplitBookMembers(bookIDs []string, chapterMaxSec int) ([]string, error) {
	return dedupengine.RecheckSplitBookMembers(h.store, bookIDs, chapterMaxSec)
}

// headSplitWriter is HEAD's writes for the split-book cores: the candidate rows
// in the shared Pebble DB and the merge over the main store.
type headSplitWriter struct {
	store      pluginStore
	candidates *dedupengine.SplitBookStore
}

func (h headSplitWriter) SaveAll(cands []dedupengine.SplitBookCandidate) error {
	return h.candidates.SaveAll(cands)
}

func (h headSplitWriter) Delete(candidateID string) error { return h.candidates.Delete(candidateID) }

func (h headSplitWriter) MergeSplitBookClusterRechecked(bookIDs []string, keepID, suggestedTitle, opID string) (*dedupengine.SplitBookMergeResult, error) {
	return dedupengine.MergeSplitBookClusterRechecked(h.store, bookIDs, keepID, suggestedTitle,
		dedupengine.SplitMergeOptions{OperationID: opID})
}
