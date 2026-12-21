// file: internal/plugins/dedup/book_locks_test.go
// guid: a6eca9d7-9839-426d-8911-509231d9ada0

package dedup

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// groupFixture is a GroupReader with one version group, vg-1 = {a, b}, and a
// book c in no group.
type groupFixture struct{}

func (groupFixture) GetBookByID(id string) (*database.Book, error) {
	switch id {
	case "a", "b":
		g := "vg-1"
		return &database.Book{ID: id, VersionGroupID: &g}, nil
	case "c":
		return &database.Book{ID: id}, nil
	}
	return nil, nil
}

func (groupFixture) GetBooksByVersionGroup(groupID string) ([]database.Book, error) {
	if groupID != "vg-1" {
		return nil, nil
	}
	return []database.Book{{ID: "a"}, {ID: "b"}}, nil
}

// holdOther stands in for another job holding ids with booklock.Hold; the
// returned func releases them.
func holdOther(t *testing.T, ids ...string) (release func()) {
	t.Helper()
	rel, err := booklock.Hold(context.Background(), ids...)
	require.NoError(t, err)
	return rel
}

// TestGroupLocker_WaitsOnlyForItsUnitAndGroup is the lock split-book-bulk-merge
// and quarantine-chapter-artifacts take per unit: a hold on b (a's version
// group partner) blocks a unit of a, and a hold on c does not.
func TestGroupLocker_WaitsOnlyForItsUnitAndGroup(t *testing.T) {
	l := groupLocker(groupFixture{})

	releaseC := holdOther(t, "c")
	done := make(chan struct{})
	go func() {
		defer close(done)
		rel, err := l.hold(context.Background(), "a")
		if err == nil {
			rel()
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a unit of a waited for an unrelated hold on c")
	}
	releaseC()

	releaseB := holdOther(t, "b")
	done = make(chan struct{})
	go func() {
		defer close(done)
		rel, err := l.hold(context.Background(), "a")
		if err == nil {
			rel()
		}
	}()
	select {
	case <-done:
		t.Fatal("a unit of a went ahead while its version-group partner b was held")
	case <-time.After(100 * time.Millisecond):
	}
	releaseB()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a unit of a still waiting after b was released")
	}
}

// isbnGoneStore is the index spy with one book deleted after the scan: its
// re-read under the lock answers nil.
type isbnGoneStore struct {
	*indexSpy
	gone string
}

func (s isbnGoneStore) GetBookByID(id string) (*database.Book, error) {
	if id == s.gone {
		return nil, nil
	}
	return s.indexSpy.GetBookByID(id)
}

// TestBuildISBNIndex_HoldsEachBookAndCountsGoneBooks: a held book stops only
// its own rows, and a book deleted after the scan is counted gone, gets no
// rows back, and does not keep the backfill from completing.
func TestBuildISBNIndex_HoldsEachBookAndCountsGoneBooks(t *testing.T) {
	spy, _ := newIndexSpy()
	spy.books = append(spy.books, database.BookCore{ID: "deleted", ISBN13: new("9780000000009")})
	env := buildISBNIndexEnv{
		kindEnv: headEnv(&fakeReporter{}, true),
		Store:   isbnGoneStore{indexSpy: spy, gone: "deleted"},
		Writer:  spy,
		Lock:    booklock.Hold,
	}

	releaseHeld := holdOther(t, "long-halloween")
	type out struct {
		res buildISBNIndexResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := buildISBNIndexCore(context.Background(), env)
		done <- out{res, err}
	}()

	require.Eventually(t, func() bool {
		return slices.Contains(spy.recorded(), "WriteISBN year-one 0930289560 9780930289560 ")
	}, 5*time.Second, 5*time.Millisecond, "year-one is not held and must be written")
	select {
	case <-done:
		t.Fatal("the backfill finished while long-halloween was held")
	case <-time.After(100 * time.Millisecond):
	}
	require.NotContains(t, spy.recorded(), "WriteISBN long-halloween   B000HALLOW")

	releaseHeld()
	var o out
	select {
	case o = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the backfill still waiting after long-halloween was released")
	}
	require.NoError(t, o.err)
	require.Equal(t, buildISBNIndexResult{TotalBooks: 5, BooksWithISBN: 3, IndexRows: 4, Written: 2, Gone: 1}, o.res)
	require.Contains(t, spy.recorded(), "SetISBNIndexBuilt", "a gone book does not leave the backfill incomplete")
	for _, c := range spy.recorded() {
		require.NotContains(t, c, "deleted", "a book deleted after the scan gets no index rows back")
	}
}
