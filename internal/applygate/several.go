// file: internal/applygate/several.go
// guid: d8823352-b390-4dd6-8556-d87336d50395

package applygate

import (
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ReasonSeveralBooks: the book's files are several whole books
// (database.BookRuntime.SeveralBooks, internal/wholebooks). Whatever the
// candidate, it can describe at most one of them, and applying it writes
// that one book's title, series, ASIN and cover over all of them: "Death
// Cultivator 1" (2026-12-20) held books 1-3 and sat in the review queue
// matched to book 1. The book has to be split first. An owner review does not
// lift it (ownerReviewHardReasons): the owner reviews a candidate, and the
// candidate view does not show that the files are three books.
const ReasonSeveralBooks = "several_books"

func checkSeveralBooks(rt database.BookRuntime) CheckResult {
	r := CheckResult{Name: "several_books", Outcome: OutcomeNeutral}
	if !rt.SeveralBooks() {
		return r
	}
	r.Outcome, r.Reason = OutcomeBlock, ReasonSeveralBooks
	r.Detail = "the files are " + strconv.Itoa(rt.SeparateBooks) + " separate books (" +
		string(rt.SeparateBooksReason) + "); split the book before applying metadata"
	return r
}
