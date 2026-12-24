// file: internal/dedup/engine_identifier_gate_test.go
// guid: 6e6934a1-44e9-45a5-b789-c71b541d7f74

package dedup

import (
	"context"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestIdentifiersConflict(t *testing.T) {
	tests := []struct {
		name string
		a    *database.Book
		b    *database.Book
		want bool
	}{
		{
			name: "different both-present ISBN13 conflicts after hyphen normalization",
			a:    &database.Book{ISBN13: new("978-0-00-000001-1")},
			b:    &database.Book{ISBN13: new("9780000000028")},
			want: true,
		},
		{
			name: "same normalized ISBN13 keeps pair",
			a:    &database.Book{ISBN13: new("978-0-00-000001-1")},
			b:    &database.Book{ISBN13: new("9780000000011")},
			want: false,
		},
		{
			name: "missing identifier is conservative and keeps pair",
			a:    &database.Book{ISBN13: new("9780000000011")},
			b:    &database.Book{},
			want: false,
		},
		{
			name: "same ASIN keeps pair after case normalization",
			a:    &database.Book{ASIN: new("b00case001")},
			b:    &database.Book{ASIN: new("B00CASE001")},
			want: false,
		},
		{
			name: "different both-present ASIN conflicts after case normalization",
			a:    &database.Book{ASIN: new("b00case001")},
			b:    &database.Book{ASIN: new("B00CASE002")},
			want: true,
		},
		{
			name: "nil book a is conservative",
			a:    nil,
			b:    &database.Book{ISBN13: new("9780000000011")},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := identifiersConflict(tt.a, tt.b); got != tt.want {
				t.Fatalf("identifiersConflict() = %v, want %v", got, tt.want)
			}
		})
	}
}

// "A Memory Called Empire": one entry carried the audiobook's ISBN, the other the
// hardcover's, and the pair was dropped although both had the same Audible number.
func TestUpsertExactCandidate_SameASINOutweighsISBN(t *testing.T) {
	engine, _, es := setupTestEngine(t)
	a, b := primaryBook("A", "A Memory Called Empire"), primaryBook("B", "A Memory Called Empire")
	a.ASIN, b.ASIN = new("1250318955"), new("1250318955")
	a.ISBN13, b.ISBN13 = new("9781250186447"), new("9781250318954")
	c := primaryBook("C", "A Memory Called Empire")
	c.ASIN, c.ISBN13 = new("B000000001"), new("9781250318954")
	for _, pair := range [][2]*database.Book{{a, b}, {b, c}} {
		if err := engine.upsertExactCandidate(context.Background(), pair[0], pair[1], "exact", 1.0, testExactEvidence); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := es.ListCandidates(database.CandidateFilter{EntityType: "book"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].EntityAID != "A" || got[0].EntityBID != "B" {
		t.Fatalf("candidates = %+v, want only A and B", got)
	}
	if !identifiersConflict(a, b) {
		t.Error("a merge without a person must still stop on differing ISBNs")
	}
}

func TestIdentifiersRuleOut_SameASINDifferentVolumes(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"Pilgrim", "Pilgrim 4", true},
		{"Fluff", "Fluff, Book 2", true},
		{"Fluff 2", "Fluff 3", true},
		{"Fluff", "Fluff 1", false},
		{"Semper Fi", "04 - Semper Fi", false},
		{"Fluff 2", "03 - Fluff 3", true},
		{"02 - Fluff", "03 - Fluff", true},
		{"Fluff 02", "Fluff, Book 2", false},
		{"Ancillary Justice", "Ancillary Justice (Imperial Radch, Book 3)", false},
		{"A Memory Called Empire", "A Memory Called Empire", false},
	} {
		a := &database.Book{Title: tt.a, ASIN: new("B000000001"), ISBN13: new("9780000000011")}
		b := &database.Book{Title: tt.b, ASIN: new("B000000001"), ISBN13: new("9780000000028")}
		if got := identifiersRuleOut(a, b); got != tt.want || identifiersRuleOut(b, a) != got {
			t.Errorf("%q vs %q: ruled out = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestUpsertExactCandidate_DropsConflictingIdentifiers(t *testing.T) {
	engine, _, es := setupTestEngine(t)

	conflictA := primaryBook("CONFLICT_A", "Shared Intro")
	conflictA.ISBN13 = new("978-0-00-000001-1")
	conflictB := primaryBook("CONFLICT_B", "Shared Intro")
	conflictB.ISBN13 = new("9780000000028")
	sameA := primaryBook("SAME_A", "Shared Intro")
	sameA.ISBN13 = new("978-0-00-000003-5")
	sameB := primaryBook("SAME_B", "Shared Intro")
	sameB.ISBN13 = new("9780000000035")
	missingA := primaryBook("MISSING_A", "Shared Intro")
	missingA.ISBN13 = new("9780000000042")
	missingB := primaryBook("MISSING_B", "Shared Intro")

	if err := engine.upsertExactCandidate(context.Background(), conflictA, conflictB, "acoustid", 1.0, testExactEvidence); err != nil {
		t.Fatalf("upsert conflict pair: %v", err)
	}
	if err := engine.upsertExactCandidate(context.Background(), sameA, sameB, "acoustid", 1.0, testExactEvidence); err != nil {
		t.Fatalf("upsert same-id pair: %v", err)
	}
	if err := engine.upsertExactCandidate(context.Background(), missingA, missingB, "acoustid", 1.0, testExactEvidence); err != nil {
		t.Fatalf("upsert missing-id pair: %v", err)
	}

	cands := pendingCandidates(t, es)
	if len(cands) != 2 {
		t.Fatalf("expected same-id and missing-id pairs only, got %d: %+v", len(cands), cands)
	}
	for _, c := range cands {
		if c.EntityAID == "CONFLICT_A" || c.EntityBID == "CONFLICT_A" ||
			c.EntityAID == "CONFLICT_B" || c.EntityBID == "CONFLICT_B" {
			t.Fatalf("conflicting ISBN13 pair leaked into candidates: %+v", c)
		}
	}
}

func TestAcoustIDScan_DropsConflictingIdentifiers(t *testing.T) {
	engine, mock, es := setupTestEngine(t)

	bookA := primaryBook("BOOK_A", "Shared Intro A")
	bookA.ISBN13 = new("9780000000011")
	bookB := primaryBook("BOOK_B", "Shared Intro B")
	bookB.ISBN13 = new("9780000000028")
	books := map[string]*database.Book{"BOOK_A": bookA, "BOOK_B": bookB}

	mock.GetAllBooksFunc = func(limit, offset int) ([]database.Book, error) {
		if offset > 0 {
			return nil, nil
		}
		return []database.Book{*bookA, *bookB}, nil
	}
	mock.GetBookByIDFunc = func(id string) (*database.Book, error) {
		return books[id], nil
	}
	mock.GetBookFilesFunc = func(bookID string) ([]database.BookFile, error) {
		return []database.BookFile{{
			ID:           "FILE_" + bookID,
			BookID:       bookID,
			FilePath:     "/library/" + bookID + "/intro.mp3",
			AcoustIDSeg0: validFP80,
			AcoustIDSeg1: "different-" + bookID,
			AcoustIDSeg2: "different2-" + bookID,
			AcoustIDSeg3: "different3-" + bookID,
			AcoustIDSeg4: "different4-" + bookID,
			AcoustIDSeg5: "different5-" + bookID,
			AcoustIDSeg6: "different6-" + bookID,
		}}, nil
	}
	mock.GetBookFileByAcoustIDFunc = func(fp string) (*database.BookFile, error) {
		if fp != validFP80 {
			return nil, nil
		}
		return &database.BookFile{
			ID:       "FILE_BOOK_B",
			BookID:   "BOOK_B",
			FilePath: "/library/BOOK_B/intro.mp3",
		}, nil
	}

	if err := engine.AcoustIDScan(context.Background(), nil); err != nil {
		t.Fatalf("AcoustIDScan: %v", err)
	}
	if cands := pendingCandidates(t, es); len(cands) != 0 {
		t.Fatalf("expected conflicting ISBN13s to drop shared-fingerprint pair, got %+v", cands)
	}
}
