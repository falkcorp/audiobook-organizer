// file: internal/applygate/manual_only_library_test.go
// version: 1.0.0
// guid: 5a1d93c8-e402-4b7f-9c26-d8f40b3a7e51
// last-edited: 2026-12-02

package applygate

import (
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// moSeriesFake adds a series row to moFake.
type moSeriesFake struct {
	moFake
	series *database.Series
}

func (f moSeriesFake) GetSeriesByID(int) (*database.Series, error) { return f.series, nil }

// A Library franchise (an owner-manual library named by words alone) is held
// by every leg of the bulk-apply guard a Doctor Who book is held by: the
// series row, the title, the path, the narrator and publisher, the author
// credits, a franchise tag, a book_file path and the candidate. The list is
// injected with Batman stand-ins.
func TestBulkManualOnlyGuard_LibraryFranchise(t *testing.T) {
	t.Cleanup(franchise.ReplaceLibraries([]franchise.Library{
		{Franchise: "gotham-knights", Terms: []string{"Court of Owls", "Knightfall"}},
	}))
	neutral := func() *database.Book {
		return &database.Book{ID: "b", Title: "Batman: Hush", FilePath: "/lib/Unknown Author/Hush"}
	}
	sid := 3
	held := func(name string, book *database.Book, f moSeriesFake, want string) {
		t.Helper()
		g := BulkManualOnlyGuard(ManualOnlyReaders{Files: f, Series: f, Authors: f, Tags: f}, book, "")
		reason, detail := ManualOnlyDetail(book, nil, TranscribedSearch{}, g)
		if reason != ReasonOwnerManualOnly || !strings.Contains(detail, want) {
			t.Errorf("%s: reason=%q detail=%q, want owner_manual_only mentioning %q", name, reason, detail, want)
		}
	}
	// Series membership alone (a neutral title and path).
	b := neutral()
	b.SeriesID = &sid
	held("series", b, moSeriesFake{series: &database.Series{ID: sid, Name: "The Court of Owls Saga"}}, "series")
	// Title, path, narrator, publisher: read without a store.
	b = neutral()
	b.Title = "Batman: Knightfall - Part 1"
	held("title", b, moSeriesFake{}, "title")
	b = neutral()
	b.FilePath = "/lib/Court of Owls/Hush"
	held("path", b, moSeriesFake{}, "path")
	b = neutral()
	b.Narrator = new("Knightfall")
	held("narrator", b, moSeriesFake{}, "narrator")
	b = neutral()
	b.Publisher = new("Court of Owls Audio")
	held("publisher", b, moSeriesFake{}, "publisher")
	// A book_file path and a franchise tag.
	held("file", neutral(), moSeriesFake{moFake: moFake{files: []database.BookFile{{FilePath: "/lib/x/Knightfall/01.mp3"}}}}, "file")
	held("tag", neutral(), moSeriesFake{moFake: moFake{tags: []database.BookTag{{Tag: "franchise:gotham-knights"}}}}, "tag")

	// The candidate's own series names it.
	c := &metafetch.MetadataCandidate{Title: "Hush", Series: "The Court of Owls Saga"}
	if reason, detail := ManualOnlyDetail(neutral(), c, TranscribedSearch{}, ManualOnlyGuard{Bulk: true}); reason != ReasonOwnerManualOnly || !strings.Contains(detail, "candidate series") {
		t.Errorf("candidate series: reason=%q detail=%q", reason, detail)
	}

	// An unrelated Batman book, with the same readers, is not held.
	f := moSeriesFake{series: &database.Series{ID: sid, Name: "Batman: The Long Halloween"}}
	b = neutral()
	b.SeriesID = &sid
	g := BulkManualOnlyGuard(ManualOnlyReaders{Files: f, Series: f, Authors: f, Tags: f}, b, "")
	if reason, detail := ManualOnlyDetail(b, nil, TranscribedSearch{}, g); reason != "" {
		t.Errorf("unrelated book held: %s %s", reason, detail)
	}
	if held, detail, err := BookManualOnly(ManualOnlyReaders{Files: f, Series: f, Authors: f, Tags: f}, b); err != nil || held {
		t.Errorf("BookManualOnly unrelated: held=%v detail=%q err=%v", held, detail, err)
	}
}

// The production list is what the guard reads when nothing is injected: a book
// whose series or title is a term of DefaultLibraries is held.
func TestIsOwnerManualOnly_DefaultLibraries(t *testing.T) {
	for _, l := range franchise.DefaultLibraries() {
		for _, term := range l.Terms {
			if !IsOwnerManualOnly("", term) || !IsOwnerManualOnly("/lib/"+term+"/x.m4b", "") {
				t.Errorf("term %q of %s is not held", term, l.Franchise)
			}
		}
	}
}
