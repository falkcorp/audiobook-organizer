// file: internal/search/index_answers_test.go
// guid: bf2f4eff-8092-4045-8972-dd1f528972c5

package search_test

// The translator's answers on a real index. HEAD held them to its own
// BleveIndex; ruling R20 deleted that, so they now run where production
// search runs: books' full-text index on core's engine
// (searchindextest.DocEngine), reached through searchindex.Searcher, which
// converts the translator's bleve query onto the index contract.
//
// testIndex keeps the method names HEAD's tests called on BleveIndex, so each
// test reads as it did; writes are batched and reach the index at the next
// search.

import (
	"context"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2/search/query"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// SearchResult is one hit, as HEAD's BleveIndex returned it (the ID is all
// these tests read).
type SearchResult struct {
	BookID string
}

type testIndex struct {
	t       testing.TB
	d       *searchindextest.DocEngine
	pending []search.BookDocument
	deleted []string
}

func openTestIndex(t *testing.T) *testIndex {
	t.Helper()
	return &testIndex{t: t, d: searchindextest.OpenDocs(t, nil)}
}

func (x *testIndex) IndexBook(doc search.BookDocument) error {
	x.pending = append(x.pending, doc)
	return nil
}

func (x *testIndex) DeleteBook(id string) error {
	x.flush()
	x.deleted = append(x.deleted, id)
	return nil
}

func (x *testIndex) flush() {
	x.t.Helper()
	if len(x.pending) > 0 {
		x.d.Put(x.t, x.pending...)
		x.pending = nil
	}
	if len(x.deleted) > 0 {
		x.d.Delete(x.t, x.deleted...)
		x.deleted = nil
	}
}

func (x *testIndex) SearchNative(q query.Query, from, size int) ([]SearchResult, uint64, error) {
	x.flush()
	ids, total, err := x.d.Searcher.IDs(context.Background(), q, from, size)
	if err != nil {
		return nil, 0, err
	}
	hits := make([]SearchResult, len(ids))
	for i, id := range ids {
		hits[i] = SearchResult{BookID: id}
	}
	return hits, total, nil
}

// Search runs a search in the app's query language (HEAD's BleveIndex.Search
// took bleve's query-string syntax; every query these tests send means the
// same in both).
func (x *testIndex) Search(text string, from, size int) ([]SearchResult, uint64, error) {
	if size <= 0 {
		size = 20
	}
	ast, err := search.ParseQuery(text)
	if err != nil {
		return nil, 0, err
	}
	q, _, err := search.TranslateAt(ast, time.Now())
	if err != nil {
		return nil, 0, err
	}
	return x.SearchNative(q, from, size)
}

// DocCount is the number of documents the index holds.
func (x *testIndex) DocCount() (uint64, error) {
	x.flush()
	return x.d.Searcher.Count(context.Background())
}

func (x *testIndex) FacetCounts(size int) (genres, languages, tags map[string]int, err error) {
	x.flush()
	return x.d.Searcher.FacetCounts(context.Background(), size)
}

var dateTestNow = time.Date(2026, time.October, 18, 12, 0, 0, 0, time.UTC)

func dayAgo(n int) *time.Time {
	t := dateTestNow.AddDate(0, 0, -n)
	return &t
}

func sameStrings(a, b []string) bool { return slices.Equal(a, b) }

// From bleve_date_test.go.
// dateSearch runs q against idx with the fixed now and returns the sorted ids.
func dateSearch(t *testing.T, idx *testIndex, q string) []string {
	t.Helper()
	ast, err := search.ParseQuery(q)
	if err != nil {
		t.Fatalf("parse %q: %v", q, err)
	}
	bq, _, err := search.TranslateAt(ast, dateTestNow)
	if err != nil {
		t.Fatalf("translate %q: %v", q, err)
	}
	hits, _, err := idx.SearchNative(bq, 0, 100)
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	ids := hitIDs(hits)
	sort.Strings(ids)
	return ids
}

// From bleve_date_test.go.
func seedDateIndex(t *testing.T) *testIndex {
	t.Helper()
	idx := openTestIndex(t)
	for _, d := range []search.BookDocument{
		{BookID: "b1", Title: "Recent One", DateAdded: dayAgo(3), DateModified: dayAgo(1)},
		{BookID: "b2", Title: "Last Week Edge", DateAdded: dayAgo(6), DateModified: dayAgo(5)},
		{BookID: "b3", Title: "Old One", DateAdded: dayAgo(40), DateModified: dayAgo(40)},
		{BookID: "b4", Title: "Ancient One", DateAdded: dayAgo(400), DateModified: dayAgo(2)},
		{BookID: "b5", Title: "No Dates At All"},
	} {
		if err := idx.IndexBook(d); err != nil {
			t.Fatalf("index %s: %v", d.BookID, err)
		}
	}
	return idx
}

// From bleve_date_test.go.
// TestIndexAnswers_DateAddedRelative is the translator/index half of the D76
// acceptance: date_added:>-7d finds the books added in the last seven days and
// not older ones, nor a book that carries no date.
func TestIndexAnswers_DateAddedRelative(t *testing.T) {
	idx := seedDateIndex(t)

	for _, tc := range []struct {
		q    string
		want []string
	}{
		{"date_added:>-7d", []string{"b1", "b2"}},
		{"date_added:<-7d", []string{"b3", "b4"}},
		{"date_added:>-1y", []string{"b1", "b2", "b3"}},
		{"date_added:-7d..now", []string{"b1", "b2"}},
		{"added:>-7d", []string{"b1", "b2"}},
		{"date_modified:>-3d", []string{"b1", "b4"}},
		{"modified:>-3d", []string{"b1", "b4"}},
		{"date_modified:-10d..-4d", []string{"b2"}},
		// Absolute dates keep working, day granularity on equality.
		{"date_added:>2026-10-01", []string{"b1", "b2"}},
		{"date_added:2026-10-15", []string{"b1"}}, // dateTestNow-3d is 2026-10-15 12:00
		{"date_added:2026-10-14", []string(nil)},
		// A negation keeps the book with no date.
		{"-date_added:>-7d", []string{"b3", "b4", "b5"}},
		// Combined with free text.
		{"date_added:>-7d Recent", []string{"b1"}},
	} {
		got := dateSearch(t, idx, tc.q)
		if !sameStrings(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
}

// From bleve_index_test.go.
func TestIndexAnswers_IndexAndSearch(t *testing.T) {
	idx := openTestIndex(t)

	docs := []search.BookDocument{
		{BookID: "b1", Title: "The Way of Kings", Author: "Brandon Sanderson", Series: "Stormlight Archive", SeriesNumber: 1, Year: 2010, Format: "m4b"},
		{BookID: "b2", Title: "Words of Radiance", Author: "Brandon Sanderson", Series: "Stormlight Archive", SeriesNumber: 2, Year: 2014, Format: "m4b"},
		{BookID: "b3", Title: "The Fifth Season", Author: "N. K. Jemisin", Series: "Broken Earth", SeriesNumber: 1, Year: 2015, Format: "mp3"},
	}
	for _, d := range docs {
		if err := idx.IndexBook(d); err != nil {
			t.Fatalf("index %s: %v", d.BookID, err)
		}
	}

	got, err := idx.DocCount()
	if err != nil {
		t.Fatalf("doccount: %v", err)
	}
	if got != 3 {
		t.Errorf("DocCount = %d, want 3", got)
	}

	// Author match — should find both Sanderson books.
	hits, total, err := idx.Search("author:sanderson", 0, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if total != 2 {
		t.Errorf("total = %d, want 2 (both Sanderson books)", total)
	}
	if len(hits) != 2 {
		t.Errorf("hits = %d, want 2", len(hits))
	}

	// Title stemming — "kings" should match "Kings" (English stemmer).
	hits, _, err = idx.Search("title:kings", 0, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].BookID != "b1" {
		t.Errorf("title:kings hits = %v, want [b1]", hitIDs(hits))
	}
}

// From bleve_index_test.go.
func TestIndexAnswers_Reindex(t *testing.T) {
	idx := openTestIndex(t)

	_ = idx.IndexBook(search.BookDocument{BookID: "b1", Title: "The Way of Kings", Author: "Sanderson"})
	// Re-index with new author.
	_ = idx.IndexBook(search.BookDocument{BookID: "b1", Title: "The Way of Kings", Author: "Someone Else"})

	hits, _, _ := idx.Search("author:sanderson", 0, 10)
	if len(hits) != 0 {
		t.Errorf("re-index should have replaced author; still found %d hits", len(hits))
	}
	hits, _, _ = idx.Search("author:someone", 0, 10)
	if len(hits) != 1 {
		t.Errorf("re-index should find new author; got %d hits", len(hits))
	}
}

// From bleve_index_test.go.
func TestIndexAnswers_Delete(t *testing.T) {
	idx := openTestIndex(t)

	_ = idx.IndexBook(search.BookDocument{BookID: "b1", Title: "Test One"})
	_ = idx.IndexBook(search.BookDocument{BookID: "b2", Title: "Test Two"})

	if err := idx.DeleteBook("b1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	c, _ := idx.DocCount()
	if c != 1 {
		t.Errorf("DocCount after delete = %d, want 1", c)
	}

	// Delete of absent ID is a no-op (not an error).
	if err := idx.DeleteBook("nonexistent"); err != nil {
		t.Errorf("delete of absent ID should not error, got: %v", err)
	}
}

// From bleve_index_test.go.
// TestIndexAnswers_FreeTextBoost_TitleRanksAboveDescription is an
// end-to-end pin for the free-text field-boost fan-out in
// translateFreeText: the same term appearing in doc a's title
// (boost 3.0) must outrank it appearing only in doc b's description
// (boost 0.5).
func TestIndexAnswers_FreeTextBoost_TitleRanksAboveDescription(t *testing.T) {
	idx := openTestIndex(t)

	docs := []search.BookDocument{
		{BookID: "a", Title: "Wandering Wizard", Author: "Someone"},
		{BookID: "b", Title: "Unrelated Book", Description: "A wizard walks into a bar."},
	}
	for _, d := range docs {
		if err := idx.IndexBook(d); err != nil {
			t.Fatalf("index %s: %v", d.BookID, err)
		}
	}

	ast, err := search.ParseQuery("wizard")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	bq, _, err := search.TranslateAt(ast, time.Now())
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	hits, total, err := idx.SearchNative(bq, 0, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (both a and b match \"wizard\")", total)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2", len(hits))
	}
	if hits[0].BookID != "a" {
		t.Errorf("top hit = %s, want a (title boost 3.0 should outrank description boost 0.5); order = %v", hits[0].BookID, hitIDs(hits))
	}
}

// From bleve_index_test.go.
// TestIndexAnswers_FreeTextRecall_TagOnlyMatchStillReturned is the
// anti-over-suppression pin: a doc matching a free-text term ONLY
// via a non-boosted _all field (tags, not in textFieldBoosts) must
// still be returned via the unfielded fallback child.
func TestIndexAnswers_FreeTextRecall_TagOnlyMatchStillReturned(t *testing.T) {
	idx := openTestIndex(t)

	// "zephyr" is unaffected by the English stemmer (stems to itself),
	// so it isolates the recall behavior under test from an unrelated
	// analyzer-mismatch quirk between the tags field's "standard"
	// analyzer and the _all composite field's default "en" analyzer.
	if err := idx.IndexBook(search.BookDocument{BookID: "c", Title: "Something Else", Tags: []string{"zephyr"}}); err != nil {
		t.Fatalf("index: %v", err)
	}

	ast, err := search.ParseQuery("zephyr")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	bq, _, err := search.TranslateAt(ast, time.Now())
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	hits, total, err := idx.SearchNative(bq, 0, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if total != 1 || len(hits) != 1 || hits[0].BookID != "c" {
		t.Errorf("tag-only match = %v (total %d), want [c]", hitIDs(hits), total)
	}
}

// From bleve_index_test.go.
func hitIDs(hits []SearchResult) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.BookID
	}
	return out
}

// From bleve_index_test.go.
// TestIndexAnswers_FacetCounts_KnownDocs indexes fixture docs with known
// genres/languages/tags and asserts the exact count maps FacetCounts
// returns (INIT-4 T4).
func TestIndexAnswers_FacetCounts_KnownDocs(t *testing.T) {
	idx := openTestIndex(t)

	docs := []search.BookDocument{
		{BookID: "a", Title: "A", Genre: "Fantasy", Language: "en", Tags: []string{"epic", "series"}},
		{BookID: "b", Title: "B", Genre: "Fantasy", Language: "en", Tags: []string{"epic"}},
		// Genre uses a single-word value (no hyphen/space) because the
		// genre field's "standard" analyzer tokenizes on punctuation, so a
		// hyphenated value like "Sci-Fi" would fragment into two facet
		// terms ("sci", "fi") rather than staying one term — orthogonal to
		// what FacetCounts itself needs to prove here.
		{BookID: "c", Title: "C", Genre: "Mystery", Language: "fr", Tags: []string{"series"}},
	}
	for _, d := range docs {
		if err := idx.IndexBook(d); err != nil {
			t.Fatalf("index %s: %v", d.BookID, err)
		}
	}

	genres, languages, tags, err := idx.FacetCounts(0)
	if err != nil {
		t.Fatalf("FacetCounts: %v", err)
	}

	wantGenres := map[string]int{"fantasy": 2, "mystery": 1}
	if !reflect.DeepEqual(genres, wantGenres) {
		t.Errorf("genres = %v, want %v", genres, wantGenres)
	}
	wantLanguages := map[string]int{"en": 2, "fr": 1}
	if !reflect.DeepEqual(languages, wantLanguages) {
		t.Errorf("languages = %v, want %v", languages, wantLanguages)
	}
	wantTags := map[string]int{"epic": 2, "series": 2}
	if !reflect.DeepEqual(tags, wantTags) {
		t.Errorf("tags = %v, want %v", tags, wantTags)
	}
}

// From bleve_index_test.go.
// TestIndexAnswers_FacetCounts_EmptyIndex pins the empty-library edge case:
// an open index with zero documents returns empty (never nil) maps and no
// error.
func TestIndexAnswers_FacetCounts_EmptyIndex(t *testing.T) {
	idx := openTestIndex(t)

	genres, languages, tags, err := idx.FacetCounts(0)
	if err != nil {
		t.Fatalf("FacetCounts: %v", err)
	}
	if genres == nil || len(genres) != 0 {
		t.Errorf("genres = %v, want empty non-nil map", genres)
	}
	if languages == nil || len(languages) != 0 {
		t.Errorf("languages = %v, want empty non-nil map", languages)
	}
	if tags == nil || len(tags) != 0 {
		t.Errorf("tags = %v, want empty non-nil map", tags)
	}
}

// From date_interval_test.go.
func TestDateEdges_BleveDateAdded(t *testing.T) {
	idx := openTestIndex(t)
	at := search.IntervalInstant
	if err := idx.IndexBook(search.BookDocument{BookID: "b1", Title: "Edge", DateAdded: &at}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range search.IntervalCases {
		got := dateSearch(t, idx, "date_added:"+tc.Term)
		if has := len(got) == 1; has != tc.Want {
			t.Errorf("date_added:%s on a book added 2026-03-31T15:00Z: matched=%v, want %v", tc.Term, has, tc.Want)
		}
	}
}

// From date_interval_test.go.
// "[a TO b]" is the bracketed spelling of a..b and reads the same way.
func TestDateEdges_BracketRangeIncludesTheWholeUpperDay(t *testing.T) {
	idx := openTestIndex(t)
	at := search.IntervalInstant
	if err := idx.IndexBook(search.BookDocument{BookID: "b1", Title: "Edge", DateAdded: &at}); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]bool{
		"date_added:[2026-03-01 TO 2026-03-31]": true,
		"date_added:[2026-03-01 TO 2026-03-30]": false,
	} {
		got := dateSearch(t, idx, q)
		if has := len(got) == 1; has != want {
			t.Errorf("%s: matched=%v, want %v", q, has, want)
		}
	}
}

// From date_interval_test.go.
// NIT5: date_added:(a|b) is two date terms, found through the index, and a bad
// alternative is an error rather than a silent miss.
func TestIndexAnswers_DateAlternation(t *testing.T) {
	idx := seedDateIndex(t)
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{"date_added:(2026-10-15|2026-10-12)", []string{"b1", "b2"}},
		{"date_added:(2026-10-15)", []string{"b1"}},
		{"date_added:(-3d|-6d)", []string{"b1", "b2"}}, // relative terms are instants; the seed rows sit exactly on them
		{"-date_added:(2026-10-15|2026-10-12)", []string{"b3", "b4", "b5"}},
	} {
		got := dateSearch(t, idx, tc.q)
		if !sameStrings(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
	ast, err := search.ParseQuery("date_added:(2026-10-15|garbage)")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, terr := search.TranslateAt(ast, dateTestNow); terr == nil {
		t.Error("an unparseable alternative must be an error, not an empty match")
	}
}

// From per_user_alternation_test.go.
// For one instant and one alternation the Go matcher (last_played, per-user) and
// the Bleve translation (date_added, indexed) must give the same answer: the two
// engines read their bounds from one interval, and an alternation is an OR in both.
func TestPerUserAlternation_AgreesWithBleveOnDates(t *testing.T) {
	instants := []time.Time{
		time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 31, 15, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 31, 23, 59, 59, 999_999_999, time.UTC),
		time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 2, 14, 8, 0, 0, 0, time.UTC),
	}
	terms := []string{
		"(2026-03-31|2026-01-01)",
		"(2026-03-31|2026-04-01)",
		"(2026-03-31T15:00:00Z|2026-01-01)",
		"(2026-01-01|2026-03-31T23:59:59.999999999Z)",
		"(2026-03-30|2026-02-14)",
		"(2026-02-14)",
	}
	for _, at := range instants {
		idx := openTestIndex(t)
		a := at
		if err := idx.IndexBook(search.BookDocument{BookID: "b1", Title: "Edge", DateAdded: &a}); err != nil {
			t.Fatal(err)
		}
		state := &database.UserBookState{LastActivityAt: at}
		for _, term := range terms {
			bleve := len(dateSearch(t, idx, "date_added:"+term)) == 1
			goMatch := matchPerUser(t, state, "last_played:"+term)
			if bleve != goMatch {
				t.Errorf("%s %s: bleve date_added=%v but matcher last_played=%v", at.Format(time.RFC3339Nano), term, bleve, goMatch)
			}
			// And the negated forms agree with each other and invert the plain one.
			bleveNot := len(dateSearch(t, idx, "-date_added:"+term)) == 1
			goNot := matchPerUser(t, state, "-last_played:"+term)
			if bleveNot != goNot || goNot == goMatch {
				t.Errorf("%s -%s: bleve=%v matcher=%v (plain %v)", at.Format(time.RFC3339Nano), term, bleveNot, goNot, goMatch)
			}
		}
	}
}

// From tag_terms_test.go.
// TestTagsIndexFieldMatchesByWord_WhichIsWhyTagIsNotAnIndexTerm documents the
// behaviour that makes tag: an exact filter applied outside the index. If the tags
// field is ever mapped as a real keyword (bookMappingVersion bump + reindex) this
// test starts failing and the exact filter can move back into the index.
func TestTagsIndexFieldMatchesByWord_WhichIsWhyTagIsNotAnIndexTerm(t *testing.T) {
	idx := openTestIndex(t)
	for _, d := range []search.BookDocument{
		{BookID: "b1", Title: "Hush", Tags: []string{"to-read"}},
		{BookID: "b2", Title: "Year One", Tags: []string{"read"}},
		{BookID: "b3", Title: "Knightfall", Tags: []string{"dark-knight"}},
		{BookID: "b4", Title: "Beyond", Tags: []string{"knight"}},
	} {
		if err := idx.IndexBook(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{`tags:"to-read"`, []string{"b1", "b2"}},
		{`tags:"knight"`, []string{"b3", "b4"}},
	} {
		bq, _, err := search.TranslateAt(mustParse(t, tc.q), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		hits, _, err := idx.SearchNative(bq, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		got := hitIDs(hits)
		sort.Strings(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: the index answered %v, want the by-word answer %v", tc.q, got, tc.want)
		}
	}
}

func mustParse(t *testing.T, q string) search.Node {
	t.Helper()
	n, err := search.ParseQuery(q)
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", q, err)
	}
	return n
}

func matchPerUser(t *testing.T, state *database.UserBookState, q string) bool {
	t.Helper()
	ast, err := search.ParseQuery(q)
	if err != nil {
		t.Fatalf("%s: parse: %v", q, err)
	}
	_, pu, err := search.TranslateAt(ast, dateTestNow)
	if err != nil {
		t.Fatalf("%s: translate: %v", q, err)
	}
	return search.MatchPerUserFilters(state, pu, dateTestNow)
}
