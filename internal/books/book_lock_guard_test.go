// file: internal/books/book_lock_guard_test.go
// guid: 828ac4e4-73dd-415b-b906-385499ab5edb

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// Owner rule (2026-12-21): every job runs beside every other job, the library
// scan included, as long as they touch different books. Per-book locking is the
// default: a kind that writes books/books declares Effects.PerItem(books) and
// locks each book it writes with internal/booklock. A kind that cannot (a
// whole-index pass, a journal revert) declares Effects.WholeKind(reason) where
// the kind is defined, saying why. A whole-kind writer blocks every scan batch
// (and is blocked by them) for its whole run, whatever books it touches.
//
// This guard fails a books writer with neither declaration, one with both, and
// a WholeKind reason on a kind that does not write books. The number of
// WholeKind kinds may only go down.

// maxWholeKindBookWriters is how many registered kinds may declare WholeKind
// while writing books/books. Lower it when a kind is converted to PerItem;
// raising it needs the owner's OK.
const maxWholeKindBookWriters = 10

func TestBookLockGuard_PerBookIsTheDefault(t *testing.T) {
	books := tasks.Res("books", "books")
	whole := 0
	for k, d := range registeredBooksKinds(t) {
		e := tasks.CommonOf(d).Effects
		writes := slices.Contains(e.WriteSet(), books)
		perItem := slices.Contains(e.PerItemSet(), books)
		// The reason for books/books: WholeKindOf(reason, books) or, for all
		// its writes, WholeKind(reason).
		reason := e.WholeKindReasonOf(books)
		switch {
		case writes && perItem && reason != "":
			t.Errorf("%s declares both PerItem(books) and WholeKind(%q): pick one", k, reason)
		case writes && !perItem && reason == "":
			t.Errorf("%s writes books/books for its whole run, so every scan batch waits for it and it waits for every batch. "+
				"Declare Effects.PerItem(books) and lock each book it writes with internal/booklock "+
				"(Hold before reading the book, release after writing it), or declare Effects.WholeKind(reason) saying why it cannot", k)
		case !writes && e.WholeKindReason() != "":
			t.Errorf("%s does not write books/books but declares WholeKind(%q): remove it, or name the resources it does hold for the run with WholeKindOf", k, e.WholeKindReason())
		}
		if writes && !perItem && reason != "" {
			whole++
		}
	}
	if whole > maxWholeKindBookWriters {
		t.Errorf("%d kinds declare WholeKind for books/books, over the cap of %d. The number may only go down: "+
			"give the new kind PerItem(books) instead; raising maxWholeKindBookWriters needs the owner's OK", whole, maxWholeKindBookWriters)
	}
}
