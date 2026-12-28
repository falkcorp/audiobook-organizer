// file: internal/server/catalog_harvest_ident_marks_test.go
// guid: 11f2d244-1fba-4482-8b99-b684e5f04b72

package server

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
)

// harvestMarkStore is the slice of the store harvestMarksIdentDirty reaches:
// an author's books, their identification state and the dirty mark. Each
// mark records whether the book's lock was held when it was written (a
// TryHold of it failed).
type harvestMarkStore struct {
	books map[int][]database.BookCore
	state map[string]database.IdentStateView

	mu     sync.Mutex
	marked map[string]bool // book id -> held when marked
}

func (s *harvestMarkStore) GetBooksByAuthorIDCore(authorID int) ([]database.BookCore, error) {
	return s.books[authorID], nil
}

func (s *harvestMarkStore) IdentStateFor(bookID string) (database.IdentStateView, bool, error) {
	v, ok := s.state[bookID]
	return v, ok, nil
}

func (s *harvestMarkStore) MarkIdentDirty(bookID string) (uint64, error) {
	held := true
	if release, ok, err := booklock.TryHold(context.Background(), bookID); err == nil && ok {
		release()
		held = false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.marked[bookID] = held
	return 1, nil
}

// A changed author's unanswered primary books are marked for identification,
// each while its book is locked: the mark is the book's ident:dirty: row, one
// of the rows its lock covers, and the kind declares indexes per item on that
// promise. Answered and non-primary books are not marked.
func TestHarvestMarksIdentDirty_MarksUnderTheBookLock(t *testing.T) {
	st := &harvestMarkStore{
		books: map[int][]database.BookCore{7: {{ID: "unasked"}, {ID: "empty"}, {ID: "answered"}, {ID: "copy"}}},
		state: map[string]database.IdentStateView{
			"unasked":  {State: database.IdentUnasked, Primary: true},
			"empty":    {State: database.IdentAskedEmpty, Primary: true},
			"answered": {State: database.IdentHasCandidates, Primary: true},
			"copy":     {State: database.IdentUnasked, Primary: false},
		},
		marked: map[string]bool{},
	}
	hook := harvestMarksIdentDirty(st)
	require.NotNil(t, hook)
	hook(context.Background(), catalog.ScopeAuthor{Name: "Someone", AuthorIDs: []int{7}},
		database.CatalogAuthorState{State: database.CatalogHarvestComplete, Created: 1})

	require.Equal(t, map[string]bool{"unasked": true, "empty": true}, st.marked,
		"only the unanswered primary books are marked, each while its book is locked")
	for _, id := range []string{"unasked", "empty"} {
		release, ok, err := booklock.TryHold(context.Background(), id)
		require.NoError(t, err)
		require.True(t, ok, "%s is still locked after the hook", id)
		release()
	}
}

// The native kind declares what the hook writes: the ident:dirty: rows
// (indexes), per item, beside the catalog it writes for its whole run.
func TestCatalogHarvestNative_DeclaresTheIdentMarksPerItem(t *testing.T) {
	eff := tasks.CommonOf((&Server{}).catalogHarvestNative(t7Deps{}, nil)).Effects
	require.True(t, slices.Contains(eff.WriteSet(), t7Res(bookres.Indexes)[0]), "the hook writes ident:dirty: rows (indexes)")
	require.Equal(t, t7Res(bookres.Indexes), eff.PerItemSet())
	require.True(t, slices.Contains(eff.WriteSet(), t7Res(bookres.Catalog)[0]))
}
