// file: internal/server/author_book_lock_test.go
// guid: 8ae04fea-d545-4674-90b4-100c910d8b98

package server

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// creditsAuthor reports whether book's credits name authorID.
func creditsAuthor(t *testing.T, st *database.PebbleStore, book string, authorID int) bool {
	t.Helper()
	got, err := st.GetBookAuthors(book)
	require.NoError(t, err)
	return slices.ContainsFunc(got, func(ba database.BookAuthor) bool { return ba.AuthorID == authorID })
}

// The author merge moves each book under that book's lock: a book someone else
// holds waits, the merge's other books move meanwhile, and the held book moves
// once it is released, after which the merged author is deleted.
func TestMergeAuthorsInto_EachBookWaitsForItsOwnLockOnly(t *testing.T) {
	w := newUndoWorld(t)
	release, err := booklock.Hold(context.Background(), w.coBook)
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	type result struct {
		out       authorMergeOutcome
		cancelled bool
	}
	done := make(chan result, 1)
	go func() {
		out, cancelled := mergeAuthorsInto(context.Background(), w.st, "op-book-lock",
			authorMergeSpec{KeepID: w.keep.ID, MergeIDs: []int{w.from.ID}, HonorLocks: true}, nil, nil)
		done <- result{out, cancelled}
	}()

	require.Eventually(t, func() bool { return creditsAuthor(t, w.st, w.soloBook, w.keep.ID) },
		5*time.Second, 10*time.Millisecond, "a book nobody holds is moved")
	require.Never(t, func() bool { return !creditsAuthor(t, w.st, w.coBook, w.from.ID) },
		300*time.Millisecond, 10*time.Millisecond, "the held book is not moved under its holder")
	select {
	case <-done:
		t.Fatal("the merge finished while one of its books was held")
	default:
	}

	release()
	released = true
	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the merge did not finish after the book was released")
	}
	require.False(t, res.cancelled)
	require.Empty(t, res.out.Errors)
	require.True(t, res.out.MergedIDs[w.from.ID], "the merged author is deleted once every book moved")
	require.False(t, creditsAuthor(t, w.st, w.coBook, w.from.ID), "the released book was moved")
	require.True(t, creditsAuthor(t, w.st, w.coBook, w.keep.ID))
}
