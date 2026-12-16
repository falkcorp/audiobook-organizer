// file: internal/plugins/metafetch/asin_backfill_cleaned_title_test.go
// guid: 9fab34aa-1a0f-4d99-abc0-d54afc72ceda

package metafetch

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// A title carrying its author and a "read by" credit is searched and compared
// as the book's own name; the ISBN still has to corroborate. Compared raw, the
// credit reads as a subtitle that differs from Audible's own, a title reject.
func TestASINBackfill_CreditPackedTitleMatches(t *testing.T) {
	prod := rrProduct()
	prod.Subtitle = "A Novel"
	fa := &fakeAudible{byTitle: map[string][]metadata.AudibleIdentity{"red rising": {prod}}}
	p, s := newASINTestPlugin(t, fa)
	aid := mkAuthor(t, s, "Pierce Brown")
	b := mkBook(t, s, &database.Book{
		Title: "Red Rising - Pierce Brown - read by narrator", AuthorID: &aid,
		ISBN13: new(isbnRR), FilePath: "/x/rr.m4b",
	})

	res := runASIN(t, p, `{"dry_run":false}`).res(t)
	if got := asinOf(t, s, b.ID); got != "B00I2VWW5U" {
		t.Fatalf("asin = %q, want B00I2VWW5U (result %+v)", got, res)
	}
	if res.MatchedWritten != 1 {
		t.Fatalf("result = %+v", res)
	}
}

// Without corroboration a cleaned title is still not enough.
func TestASINBackfill_CreditPackedTitleNeedsCorroboration(t *testing.T) {
	prod := rrProduct()
	prod.ISBN = ""
	fa := &fakeAudible{byTitle: map[string][]metadata.AudibleIdentity{"red rising": {prod}}}
	p, s := newASINTestPlugin(t, fa)
	aid := mkAuthor(t, s, "Pierce Brown")
	b := mkBook(t, s, &database.Book{Title: "Red Rising - Pierce Brown", AuthorID: &aid, FilePath: "/x/rr.m4b"})

	res := runASIN(t, p, `{"dry_run":false}`).res(t)
	if got := asinOf(t, s, b.ID); got != "" {
		t.Fatalf("asin = %q, want none (result %+v)", got, res)
	}
	if res.RejectReasons[rejectUncorroborated] != 1 {
		t.Fatalf("reject reasons = %v, want uncorroborated", res.RejectReasons)
	}
}

// The parse drops a trailing "(Book 2)"; the volume rule still reads it from
// the stored title.
func TestASINBackfill_ParenVolumeSurvivesCleaning(t *testing.T) {
	prod := rrProduct()
	prod.Series = []metadata.AudibleSeriesRef{{Title: "Red Rising Saga", Sequence: "1"}}
	fa := &fakeAudible{byTitle: map[string][]metadata.AudibleIdentity{"red rising": {prod}}}
	p, s := newASINTestPlugin(t, fa)
	aid := mkAuthor(t, s, "Pierce Brown")
	b := mkBook(t, s, &database.Book{Title: "Red Rising (Book 2)", AuthorID: &aid, ISBN13: new(isbnRR), FilePath: "/x/rr2.m4b"})

	res := runASIN(t, p, `{"dry_run":false}`).res(t)
	if got := asinOf(t, s, b.ID); got != "" {
		t.Fatalf("asin = %q, want none (result %+v)", got, res)
	}
	if res.RejectReasons[rejectVolume] != 1 {
		t.Fatalf("reject reasons = %v, want volume_mismatch", res.RejectReasons)
	}
}

// A slot the title names ("Jack Reacher 17: A Wanted Man") stands in for a
// missing series row: another volume of the series is a series conflict.
func TestASINBackfill_TitleSlotVetoesOtherVolume(t *testing.T) {
	prod := metadata.AudibleIdentity{
		ASIN: "B0WANTED01", Title: "A Wanted Man", Authors: []string{"Lee Child"}, ISBN: "9780553397062",
		Series: []metadata.AudibleSeriesRef{{Title: "Jack Reacher", Sequence: "18"}},
	}
	fa := &fakeAudible{byTitle: map[string][]metadata.AudibleIdentity{"a wanted man": {prod}}}
	p, s := newASINTestPlugin(t, fa)
	aid := mkAuthor(t, s, "Lee Child")
	b := mkBook(t, s, &database.Book{
		Title: "Jack Reacher 17: A Wanted Man", AuthorID: &aid, ISBN13: new("9780553397062"), FilePath: "/x/jr.m4b",
	})

	res := runASIN(t, p, `{"dry_run":false}`).res(t)
	if got := asinOf(t, s, b.ID); got != "" {
		t.Fatalf("asin = %q, want none (result %+v)", got, res)
	}
	if res.RejectReasons[rejectSeriesConflict] != 1 {
		t.Fatalf("reject reasons = %v, want series_conflict", res.RejectReasons)
	}
}
