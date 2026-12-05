// file: internal/books/store/book_inherited_credits_test.go
// version: 1.0.0
// guid: 8d3f6b21-7c94-4e5a-b0d8-2a6c1f9e4b73
// last-edited: 2026-12-04

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInheritCredits_CopiesTheOrderedListWithoutAliasingTheSource(t *testing.T) {
	source := []BookAuthor{
		{BookID: "src", AuthorID: 7, Role: "author", Position: 0},
		{BookID: "src", AuthorID: 3, Role: "co-author", Position: 1},
	}
	b := &Book{Title: "Batman: The Long Halloween", NoDerivedCredit: true}
	b.InheritCredits(source)

	require.False(t, b.NoDerivedCredit, "a source with credits is carried, not suppressed")
	require.Equal(t, []BookAuthor{
		{AuthorID: 7, Role: "author", Position: 0},
		{AuthorID: 3, Role: "co-author", Position: 1},
	}, b.Authors)

	b.Authors[0].AuthorID = 99
	require.Equal(t, 7, source[0].AuthorID, "the new book's list must not alias the source's")
	require.Equal(t, "src", source[0].BookID, "the source's rows are not rewritten")
}

func TestInheritCredits_NoSourceCreditsMeansNoDerivedCredit(t *testing.T) {
	for _, source := range [][]BookAuthor{nil, {}} {
		b := &Book{Title: "Batman: Dark Victory", Authors: []BookAuthor{{AuthorID: 1}}}
		b.InheritCredits(source)
		require.True(t, b.NoDerivedCredit)
		require.Empty(t, b.Authors)
	}
}
