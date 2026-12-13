// file: internal/books/searchindex/search_test.go
// guid: 5672c2a2-eadc-4b1c-81ff-da9db17afe3e

package searchindex_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/falkcorp/mediacore/storage/index"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// numbered is n books "s00000".."s<n-1>" titled "Synthetic", every third one
// also "Gotham".
func numbered(n int) []search.BookDocument {
	docs := make([]search.BookDocument, n)
	for i := range docs {
		title := "Synthetic"
		if i%3 == 0 {
			title = "Synthetic Gotham"
		}
		docs[i] = search.BookDocument{BookID: fmt.Sprintf("s%05d", i), Title: title, Genre: "Noir", Language: "English"}
	}
	return docs
}

func scopeOf(ids ...string) query.Query { return bleve.NewDocIDQuery(ids) }

// titleMatch is a title: search for text.
func titleMatch(text string) query.Query {
	q := bleve.NewMatchQuery(text)
	q.SetField(searchindex.FieldTitle)
	return q
}

// TestSearcherScopesSmallAndLargeAlike: a DocIDQuery scope answers the same
// page and total whether it is small enough to be terms in the query or large
// enough to be filtered off the walked matches.
func TestSearcherScopesSmallAndLargeAlike(t *testing.T) {
	d := searchindextest.OpenDocs(t, numbered(900))
	gotham := titleMatch("gotham")
	for _, n := range []int{10, 600} { // under and over the inline scope cap
		var scope []string
		for i := range n {
			scope = append(scope, fmt.Sprintf("s%05d", i))
		}
		want := 0
		for i := range n {
			if i%3 == 0 {
				want++
			}
		}
		q := bleve.NewConjunctionQuery(gotham, scopeOf(scope...))
		ids, total := d.IDs(t, q, 0, 5)
		if total != uint64(want) || len(ids) != min(5, want) {
			t.Errorf("scope %d: %d ids, total %d; want a page of 5 and %d", n, len(ids), total, want)
		}
		all, err := d.Searcher.AllIDs(t.Context(), q)
		if err != nil || len(all) != want {
			t.Errorf("scope %d: AllIDs = %d, %v; want %d", n, len(all), err, want)
		}
		for _, id := range all {
			var i int
			if _, err := fmt.Sscanf(id, "s%05d", &i); err != nil || i >= n || i%3 != 0 {
				t.Errorf("scope %d: %s is outside the scope or not a Gotham book", n, id)
			}
		}
	}
	// An empty scope matches nothing; a past-the-end page is empty, not an error.
	if ids, total := d.IDs(t, scopeOf(), 0, 5); len(ids) != 0 || total != 0 {
		t.Errorf("empty scope = %v, %d", ids, total)
	}
}

// TestSearcherAllIDsPastTheResultWindow: more matches than the engine's
// 10,000-hit window come back whole, each once, through the ID buckets, and
// no search expands past the term cap on the way.
func TestSearcherAllIDsPastTheResultWindow(t *testing.T) {
	const n = 10500
	d := searchindextest.OpenDocs(t, numbered(n))
	all, err := d.Searcher.AllIDs(t.Context(), titleMatch("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(all)
	if len(all) != n || len(slices.Compact(slices.Clone(all))) != n || all[0] != "s00000" || all[n-1] != fmt.Sprintf("s%05d", n-1) {
		t.Fatalf("AllIDs = %d ids (%d distinct), want every one of %d", len(all), len(slices.Compact(slices.Clone(all))), n)
	}
	if got, err := d.Searcher.Count(t.Context()); err != nil || got != n {
		t.Errorf("Count = %d, %v; want %d", got, err, n)
	}
}

// TestMachineFieldsAreNotFreeText: a book's ID and its bucket are terms a
// scope searches, never words an unfielded search finds.
func TestMachineFieldsAreNotFreeText(t *testing.T) {
	d := searchindextest.OpenDocs(t, numbered(3))
	for _, text := range []string{"s00001", searchindex.IDBucket("s00001")} {
		tr, err := searchindex.Translate(text, now)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := searchindextest.Search(t, d.Index, tr.Query); len(got) != 0 {
			t.Errorf("free text %q found %v", text, got)
		}
	}
	if ids, _ := d.IDs(t, scopeOf("S00001"), 0, 5); !slices.Equal(ids, []string{"s00001"}) {
		t.Errorf("scope by ID (case folded) = %v, want [s00001]", ids)
	}
}

// TestSearcherFacetCountsAndNoIndex: the facet counts are HEAD's three maps of
// the fields' analysed terms (HEAD maps them with the standard analyzer, so a
// genre counts as its lowercased words), and a Searcher with no index is
// degraded and says so.
func TestSearcherFacetCountsAndNoIndex(t *testing.T) {
	d := searchindextest.OpenDocs(t, numbered(4))
	genres, languages, tags, err := d.Searcher.FacetCounts(t.Context(), 0)
	if err != nil || genres["noir"] != 4 || languages["english"] != 4 || len(tags) != 0 {
		t.Errorf("FacetCounts = %v %v %v, %v", genres, languages, tags, err)
	}
	var none *searchindex.Searcher = searchindex.NewSearcher(nil)
	if none.State() != index.Degraded || none.Searchable() {
		t.Errorf("no index: state %s, searchable %t", none.State(), none.Searchable())
	}
	if _, _, err := none.IDs(t.Context(), bleve.NewMatchAllQuery(), 0, 1); !errors.Is(err, index.ErrDegraded) || searchindex.Dispose(err) != searchindex.Fallback {
		t.Errorf("IDs with no index = %v, want ErrDegraded (fallback)", err)
	}
}

// TestSearcherPageEndingPastTheWindow: a page that ends past the engine's
// 10,000-hit window (the post-filter over-fetch, a cache build's whole set) is
// cut from every match rather than refused.
func TestSearcherPageEndingPastTheWindow(t *testing.T) {
	d := searchindextest.OpenDocs(t, numbered(30))
	ids, total := d.IDs(t, titleMatch("gotham"), 0, 1<<30)
	if total != 10 || len(ids) != 10 {
		t.Errorf("whole set = %d ids, total %d; want 10 and 10", len(ids), total)
	}
	ids, total = d.IDs(t, titleMatch("gotham"), 4, 20000)
	if total != 10 || len(ids) != 6 {
		t.Errorf("offset 4 = %d ids, total %d; want 6 and 10", len(ids), total)
	}
	ids, total = d.IDs(t, titleMatch("gotham"), 20000, 5)
	if total != 10 || len(ids) != 0 {
		t.Errorf("offset past the window = %d ids, total %d; want 0 and 10", len(ids), total)
	}
}
