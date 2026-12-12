// file: internal/books/searchindex/live_test.go
// guid: 8b8e95af-2d56-4dd0-80f3-d25f33939445

package searchindex_test

import (
	"slices"
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

func liveSearch(t *testing.T, l *searchindextest.LiveStore, text string) []string {
	t.Helper()
	ast, err := search.ParseQuery(text)
	if err != nil {
		t.Fatal(err)
	}
	var q query.Query
	q, _, err = search.TranslateAt(ast, now)
	if err != nil {
		t.Fatal(err)
	}
	ids, _, err := l.Searcher.IDs(t.Context(), q, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	return ids
}

func createLive(t *testing.T, s *database.PebbleStore, id, title string) {
	t.Helper()
	if _, err := s.CreateBook(&database.Book{ID: id, Title: title, FilePath: "/lib/" + id + ".m4b", Format: "m4b"}); err != nil {
		t.Fatal(err)
	}
}

// TestEveryBookWriteReachesTheIndex is HEAD's "every write path reaches the
// index queue" (internal/server's search_observer_test) on the flip's wiring:
// each write through books' store stages its book's dirty mark into its own
// batch (searchindex.Stager), and the reconciler then indexes exactly what the
// store holds. The control book is never marked.
func TestEveryBookWriteReachesTheIndex(t *testing.T) {
	const target, control = "target", "control"
	for _, p := range []struct {
		name  string
		do    func(t *testing.T, s *database.PebbleStore)
		query string
		want  []string
	}{
		{"CreateBook", func(t *testing.T, s *database.PebbleStore) { createLive(t, s, "fresh", "Fresh Arrival") },
			"title:arrival", []string{"fresh"}},
		{"UpdateBook", func(t *testing.T, s *database.PebbleStore) {
			b, err := s.GetBookByID(target)
			if err != nil {
				t.Fatal(err)
			}
			b.Title = "Updated Riddle"
			if _, err := s.UpdateBook(target, b); err != nil {
				t.Fatal(err)
			}
		}, "title:riddle", []string{target}},
		{"ModifyBook", func(t *testing.T, s *database.PebbleStore) {
			if _, err := s.ModifyBook(target, func(b *database.Book) error { b.Title = "Modified Riddle"; return nil }); err != nil {
				t.Fatal(err)
			}
		}, "title:riddle", []string{target}},
		{"FillBookMediaInfo", func(t *testing.T, s *database.PebbleStore) {
			secs := 7200
			if _, err := s.FillBookMediaInfo(target, database.BookMediaInfoPatch{Duration: &secs}); err != nil {
				t.Fatal(err)
			}
		}, "duration:>3600", []string{target}},
		{"DeleteBook", func(t *testing.T, s *database.PebbleStore) {
			if err := s.DeleteBook(target); err != nil {
				t.Fatal(err)
			}
		}, "title:original", []string{}},
		{"AddBookTag", func(t *testing.T, s *database.PebbleStore) {
			if err := s.AddBookTag(target, "penguin"); err != nil {
				t.Fatal(err)
			}
		}, "penguin", []string{target}},
		{"SetBookTags then RemoveBookTag", func(t *testing.T, s *database.PebbleStore) {
			if err := s.SetBookTags(target, []string{"penguin", "riddler"}); err != nil {
				t.Fatal(err)
			}
			if err := s.RemoveBookTag(target, "penguin"); err != nil {
				t.Fatal(err)
			}
		}, "riddler -penguin", []string{target}},
	} {
		t.Run(p.name, func(t *testing.T) {
			l := searchindextest.OpenLive(t, searchindex.Options{})
			createLive(t, l.Store, target, "Original Title")
			createLive(t, l.Store, control, "Control Title")
			l.Drain(t)
			if got := liveSearch(t, l, "title:original"); !slices.Equal(got, []string{target}) {
				t.Fatalf("before the write: title:original = %v, want [%s]", got, target)
			}
			p.do(t, l.Store)
			if l.Marks(t) == 0 {
				t.Fatalf("%s staged no dirty mark", p.name)
			}
			l.Drain(t)
			if got := liveSearch(t, l, p.query); !slices.Equal(got, p.want) {
				t.Errorf("after %s: %s = %v, want %v", p.name, p.query, got, p.want)
			}
			if got := liveSearch(t, l, "title:control"); !slices.Equal(got, []string{control}) {
				t.Errorf("the control book moved: %v", got)
			}
		})
	}
}

// TestRenameMarksReachTheIndex: an author rename writes no book row, so the
// flip marks the author's books itself (server.WithBookIndexMarks over
// GatedDB.StageCoreBatch); after the reconciler runs the new name is
// searchable and the old one is not.
func TestRenameMarksReachTheIndex(t *testing.T) {
	l := searchindextest.OpenLive(t, searchindex.Options{})
	a, err := l.Store.CreateAuthor("Edward Nygma")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Store.CreateBook(&database.Book{ID: "q", Title: "Question", AuthorID: &a.ID, FilePath: "/lib/q.m4b"}); err != nil {
		t.Fatal(err)
	}
	l.Drain(t)
	if err := l.Store.UpdateAuthorName(a.ID, "The Riddler"); err != nil {
		t.Fatal(err)
	}
	if err := l.Marker()(t.Context(), []string{"q"}); err != nil {
		t.Fatal(err)
	}
	l.Drain(t)
	if got := liveSearch(t, l, "author:riddler"); !slices.Equal(got, []string{"q"}) {
		t.Errorf("author:riddler = %v, want [q]", got)
	}
	if got := liveSearch(t, l, "author:nygma"); len(got) != 0 {
		t.Errorf("author:nygma = %v, want nothing", got)
	}
}

// TestDescriptionLimitIsReadPerDocument: the limit is a live parameter, read
// for each document the index builds, not a global read once.
func TestDescriptionLimitIsReadPerDocument(t *testing.T) {
	limit := 0
	l := searchindextest.OpenLive(t, searchindex.Options{DescriptionMaxChars: func() int { return limit }})
	desc := "alpha omega"
	if _, err := l.Store.CreateBook(&database.Book{ID: "d", Title: "Doc", Description: &desc, FilePath: "/lib/d.m4b"}); err != nil {
		t.Fatal(err)
	}
	l.Drain(t)
	if got := liveSearch(t, l, "description:omega"); !slices.Equal(got, []string{"d"}) {
		t.Fatalf("limit 0 (all): description:omega = %v, want [d]", got)
	}
	limit = 5
	if _, err := l.Store.ModifyBook("d", func(b *database.Book) error { b.Title = "Doc 2"; return nil }); err != nil {
		t.Fatal(err)
	}
	l.Drain(t)
	if got := liveSearch(t, l, "description:omega"); len(got) != 0 {
		t.Errorf("limit 5: description:omega = %v, want nothing (cut to %q)", got, "alpha")
	}
}
