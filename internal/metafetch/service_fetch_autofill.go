// file: internal/metafetch/service_fetch_autofill.go
// version: 1.0.0
// guid: 018a7edf-116b-4096-b433-173610afb632
// last-edited: 2026-11-29

package metafetch

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// recordAutoFill stamps the review status of a book a plain fetch just filled
// (FetchMetadataForBook, FetchMetadataForBookByTitle): organize's fetch-first,
// the iTunes import enrichment and the Fetch button all end here. Before this
// a fetch wrote the fields and never the status, so a book it had filled still
// read as unreviewed and stayed in the review lane and in the panel's
// "unasked/has candidates" counts.
//
// The status is database.MetadataReviewAutoFilled, never "matched" or
// "audio_confirmed". A fetch has no apply gate: it takes the best fuzzy-scored
// record and fills empty fields only (StripFilledFields), so it cannot claim
// the book IS that record. "matched" would also carry owner-grade privileges
// (merge-primary protection, an owned ASIN claim, an owner's series) a fill
// has not earned. A hand-picked apply, or an automatic apply that passes the
// gate, replaces auto_filled with matched/audio_confirmed
// (applyMetadataCandidate), so it is promotable, not terminal.
//
// Only a book that nobody has ruled on is stamped (nil, empty or "pending"): a
// book already applied, auto-filled or marked no_match keeps its status.
// MetadataSource and MetadataSourceHash are NOT stamped, for the reason
// applyMetadataCandidate gives where it keeps a title that differs from the
// candidate's: title repair reads MetadataSource as "this book's title came
// from the provider", and the hash is the dedup key, so stamping either on a
// book that does not hold the record is a false claim.
//
// The write goes through commitApply like every other field of the fetch, so
// it is a metadata_review_status history row, undone with the rest of the
// batch (UndoApplyBatch restores the previous value compare-and-set).
func recordAutoFill(book *database.Book) {
	if book == nil || !database.MetadataRuledNothing(book.MetadataReviewStatus) {
		return
	}
	status := database.MetadataReviewAutoFilled
	book.MetadataReviewStatus = &status
}

// autoFillCommitGuard is the fetch's commit guard on the row as it stands under
// the book's write lock. The fetch searched providers for seconds and read the
// book before that, so the row can have moved:
//
//   - the owner marked it "no match": the write is refused, as an automatic
//     apply refuses it (ErrMarkedNoMatch), and the author credits the apply
//     wrote are taken back (commitApply);
//   - a hand-picked apply or the gate-passing automatic apply landed
//     ("matched", "audio_confirmed") or another fetch did ("auto_filled"):
//     book.MetadataReviewStatus is put back to before's value, so
//     MergeBookChanges (which copies every field where book differs from
//     before onto the fresh row) copies no status and the fresh one stands.
//     The guard runs first inside ModifyBook, before that merge, and the
//     closure holds book.
func autoFillCommitGuard(id string, before, book *database.Book) func(fresh *database.Book) error {
	return func(fresh *database.Book) error {
		if IsMarkedNoMatch(fresh.MetadataReviewStatus) {
			return fmt.Errorf("book %s: %w", id, ErrMarkedNoMatch)
		}
		if !database.MetadataRuledNothing(fresh.MetadataReviewStatus) {
			book.MetadataReviewStatus = before.MetadataReviewStatus
		}
		return nil
	}
}
