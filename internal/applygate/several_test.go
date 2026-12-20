// file: internal/applygate/several_test.go
// guid: b165bc73-8154-4691-8f80-2ba50a04b5e0

package applygate

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// deathCultivator is the 2026-12-20 prod row: books 1-3 as one book, matched
// in the review queue to book 1.
func deathCultivator() (database.Book, []database.BookFile, metafetch.MetadataCandidate) {
	book := database.Book{Title: "Death Cultivator 1",
		FilePath: "/lib/eden Hudson/Death Cultivator/Death Cultivator"}
	files := []database.BookFile{
		{FilePath: book.FilePath + "/Death Cultivator - 01.m4b", Title: "Death Cultivator 1", Duration: database.Secs(33769), FileSize: 283316900},
		{FilePath: book.FilePath + "/Death Cultivator - 02.m4b", Title: "Death Cultivator 2", Duration: database.Secs(33109), FileSize: 276016690},
		{FilePath: book.FilePath + "/Death Cultivator - 03.m4b", Title: "Death Cultivator 3", Duration: database.Secs(32764), FileSize: 520071757},
	}
	cand := metafetch.MetadataCandidate{Title: "Death Cultivator", Author: "Eden Hudson", DurationSec: 33720, Score: 0.97}
	return book, files, cand
}

func TestSeveralBooksBlocksTheApply(t *testing.T) {
	book, files, cand := deathCultivator()
	rt := database.ComputeBookRuntime(&book, files)
	if rt.SeparateBooks != 3 {
		t.Fatalf("SeparateBooks = %d, want 3", rt.SeparateBooks)
	}
	v := Evaluate(&book, nil, rt, &cand, nil)
	if v.Allowed {
		t.Fatal("a three-book row was allowed")
	}
	if got := v.Evidence.check("several_books"); got == nil || got.Outcome != OutcomeBlock || got.Reason != ReasonSeveralBooks {
		t.Fatalf("several_books check = %+v, want a block", got)
	}
	if v.OwnerReviewOverridable() {
		t.Fatal("an owner review lifted several_books")
	}
}

func TestOneBookInPartsIsNotSeveral(t *testing.T) {
	book := database.Book{Title: "The Atlantis Plague"}
	files := []database.BookFile{
		{FilePath: "/lib/a/The Atlantis Plague - 01.mp3", Title: "The Atlantis Plague - 1_2", Duration: database.Secs(20736)},
		{FilePath: "/lib/a/The Atlantis Plague - 02.mp3", Title: "The Atlantis Plague - 2_2", Duration: database.Secs(26568)},
	}
	if rt := database.ComputeBookRuntime(&book, files); rt.SeveralBooks() {
		t.Fatalf("two parts of one book read as %d books (%s)", rt.SeparateBooks, rt.SeparateBooksReason)
	}
}
