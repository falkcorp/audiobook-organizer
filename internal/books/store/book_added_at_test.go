// file: internal/books/store/book_added_at_test.go
// version: 1.1.0
// guid: 1a7e4c92-6b3d-4f05-8e2a-9d5c0b81f736
// last-edited: 2026-12-03

package store

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// AddedAt is when the user added the book; CreatedAt is when the row was made.
// EffectiveAddedAt prefers the first and falls back to the second.
func TestEffectiveAddedAt_FallsBackToCreatedAt(t *testing.T) {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	added := time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)
	zero := time.Time{}
	cases := []struct {
		name           string
		added, created *time.Time
		want           *time.Time
	}{
		{"added wins", &added, &created, &added},
		{"no added: created", nil, &created, &created},
		{"zero added: created", &zero, &created, &created},
		{"neither", nil, nil, nil},
		{"zero created only", nil, &zero, nil},
	}
	for _, c := range cases {
		b := &Book{AddedAt: c.added, CreatedAt: c.created}
		core := b.Core()
		sum := &BookSummary{AddedAt: c.added, CreatedAt: c.created}
		for what, got := range map[string]*time.Time{"book": b.EffectiveAddedAt(), "core": core.EffectiveAddedAt(), "summary": sum.EffectiveAddedAt()} {
			if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
				t.Errorf("%s (%s): EffectiveAddedAt = %v, want %v", c.name, what, got, c.want)
			}
		}
	}
	if got := InheritedAddedAt(&Book{AddedAt: &added, CreatedAt: &created}); got == nil || !got.Equal(added) || got == &added {
		t.Errorf("InheritedAddedAt = %v, want a copy of %v", got, added)
	}
	older := time.Date(2022, 1, 1, 9, 0, 0, 0, time.UTC)
	got := EarliestInheritedAddedAt(&Book{CreatedAt: &created}, nil, &Book{AddedAt: &added, CreatedAt: &created}, &Book{CreatedAt: &older})
	if got == nil || !got.Equal(older) || got == &older {
		t.Errorf("EarliestInheritedAddedAt = %v, want a copy of %v", got, older)
	}
	if got := EarliestInheritedAddedAt(nil, &Book{}); got != nil {
		t.Errorf("EarliestInheritedAddedAt of undated rows = %v, want nil", got)
	}
}

// A whole-row UpdateBook built without AddedAt keeps the stored one (a copy
// must not drift back to the top of Recently Added because some caller wrote
// a projection); ModifyBook, which hands its callback the stored row, can
// clear it on purpose (the backfill's undo does).
func TestAddedAt_UpdateBookKeepsItModifyBookCanClearIt(t *testing.T) {
	st, err := NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	added := time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)
	b, err := st.CreateBook(&Book{Title: "Batman: Year One", FilePath: "/srv/library/year-one.m4b", AddedAt: &added})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.GetBookByID(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AddedAt == nil || !got.AddedAt.Equal(added) {
		t.Fatalf("CreateBook dropped a caller-set AddedAt: %v", got.AddedAt)
	}
	if got.CreatedAt == nil || got.CreatedAt.Equal(added) {
		t.Fatalf("CreatedAt = %v: CreateBook must still stamp the row's own creation", got.CreatedAt)
	}

	if _, err := st.UpdateBook(b.ID, &Book{Title: "Batman: Year One", FilePath: "/srv/library/year-one.m4b"}); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetBookByID(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AddedAt == nil || !got.AddedAt.Equal(added) {
		t.Fatalf("UpdateBook with no AddedAt wiped it: %v", got.AddedAt)
	}

	if _, err := st.ModifyBook(b.ID, func(x *Book) error { x.AddedAt = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetBookByID(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AddedAt != nil {
		t.Fatalf("ModifyBook could not clear AddedAt: %v", got.AddedAt)
	}
}

// The added_at sort orders by EffectiveAddedAt, and the indexed walk agrees
// with the materialised sort, with the Recently Added predicate and without.
func TestAddedAtIndexedMatchesUnindexed(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(h int) *time.Time { v := base.Add(time.Duration(h) * time.Hour); return &v }
	var books []Book
	for i := range 24 {
		id := string(rune('a'+i%26)) + "-" + time.Duration(i).String()
		b := Book{ID: id, Title: id}
		switch {
		case i%7 == 0:
			// neither: missing
		case i%3 == 0:
			// an organize copy: made late, added early
			b.CreatedAt = at(1000 + i)
			b.AddedAt = at(i / 2)
		default:
			b.CreatedAt = at(i / 2) // ties
		}
		books = append(books, b)
	}
	build := func(enabled []string) *MemStore {
		t.Helper()
		SetEnabledSortIndexes(enabled)
		t.Cleanup(func() { SetEnabledSortIndexes(nil) })
		m, err := NewMemStore()
		if err != nil {
			t.Fatalf("NewMemStore: %v", err)
		}
		seedMemStore(t, m, books, nil, nil, nil)
		return m
	}
	indexed := build([]string{"year", "added_at"})
	if !CanPushDownSort("added_at") {
		t.Fatal("added_at should be push-downable with its index enabled")
	}
	plain := build([]string{"year"})
	read := func(m *MemStore, enabled []string, limit int, f BookSummaryFilter) []BookSummary {
		t.Helper()
		SetEnabledSortIndexes(enabled)
		out, err := m.GetBookSummaries(limit, 0, f)
		if err != nil {
			t.Fatalf("GetBookSummaries: %v", err)
		}
		return out
	}
	dated := func(b *Book) bool { return b.EffectiveAddedAt() != nil }
	for name, f := range map[string]BookSummaryFilter{"all": {}, "recently_added_predicate": {Predicate: dated}} {
		for _, asc := range []bool{true, false} {
			for _, limit := range []int{0, 10} {
				ff := f
				ff.SortBy, ff.SortAscending = "added_at", asc
				got := read(indexed, []string{"year", "added_at"}, limit, ff)
				want := read(plain, []string{"year"}, limit, ff)
				if summaryIDLine(got) != summaryIDLine(want) {
					t.Errorf("%s asc=%v limit=%d: indexed and unindexed differ\n  indexed:   %s\n  unindexed: %s",
						name, asc, limit, summaryIDLine(got), summaryIDLine(want))
				}
			}
		}
	}

	// Newest first by ADDED time: no organize copy (created at hour 1000+)
	// heads the list, and every value is non-increasing.
	SetEnabledSortIndexes([]string{"year", "added_at"})
	page, err := indexed.GetBookSummaries(0, 0, BookSummaryFilter{SortBy: "added_at", Predicate: dated})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) == 0 {
		t.Fatal("empty page: fixture not exercised")
	}
	var prev *time.Time
	for i := range page {
		eff := page[i].EffectiveAddedAt()
		if eff == nil {
			t.Fatalf("row %s has no date but passed the predicate", page[i].ID)
		}
		if prev != nil && eff.After(*prev) {
			t.Fatalf("row %s (%v) after %v: not newest-first by added time", page[i].ID, eff, prev)
		}
		if eff.After(base.Add(500 * time.Hour)) {
			t.Fatalf("row %s ordered by its creation time %v, not its added time", page[i].ID, eff)
		}
		prev = eff
	}
}

// addedAtObserver records the books a ChangeObserver is told about.
type addedAtObserver struct {
	mu      sync.Mutex
	changed []string
}

func (o *addedAtObserver) BooksChanged(ids ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.changed = append(o.changed, ids...)
}
func (o *addedAtObserver) BooksNeedReindex(...string)   {}
func (o *addedAtObserver) BookCreditsChanged(...string) {}
func (o *addedAtObserver) AuthorRenamed(int)            {}
func (o *addedAtObserver) SeriesRenamed(int)            {}

func (o *addedAtObserver) saw(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Contains(o.changed, id)
}

// A write that sets or clears AddedAt reports the book to the store's change
// observer, which is how the search index (date_added) and the result cache
// follow it (internal/server/search_observer.go): the backfill's writes and
// their revert re-index the books they touch, with no rebuild. A row that is
// never written keeps AddedAt nil, and its document's date_added is its
// created_at as before.
func TestAddedAt_WritesReachTheChangeObserver(t *testing.T) {
	st, err := NewPebbleStoreInMemory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	b, err := st.CreateBook(&Book{Title: "Batman: Year One", FilePath: "/srv/library/year-one.m4b", Format: "m4b"})
	if err != nil {
		t.Fatal(err)
	}
	set := func(v *time.Time) {
		t.Helper()
		o := &addedAtObserver{}
		st.SetChangeObserver(o)
		defer st.ClearChangeObserver(o)
		if _, err := st.ModifyBook(b.ID, func(x *Book) error { x.AddedAt = v; return nil }); err != nil {
			t.Fatal(err)
		}
		if !o.saw(b.ID) {
			t.Fatalf("setting AddedAt to %v did not report book %s to the change observer", v, b.ID)
		}
	}
	added := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	set(&added)
	set(nil)
}
