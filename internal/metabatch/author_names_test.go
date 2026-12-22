// file: internal/metabatch/author_names_test.go
// guid: 1da9d49b-4033-420f-874a-e5947cb7bc10

package metabatch

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

type fakeCredits struct {
	links map[string][]database.BookAuthor
	names map[int]string
}

func (f fakeCredits) GetBookAuthors(id string) ([]database.BookAuthor, error) {
	if id == "unreadable" {
		return nil, errors.New("read failed")
	}
	return f.links[id], nil
}

func (f fakeCredits) GetAuthorByID(id int) (*database.Author, error) {
	if n, ok := f.names[id]; ok {
		return &database.Author{ID: id, Name: n}, nil
	}
	return nil, nil
}

func TestResolveAuthorNames(t *testing.T) {
	one, two, gone := 1, 2, 9
	store := fakeCredits{
		links: map[string][]database.BookAuthor{"credit": {{AuthorID: 2}}, "dangling": {{AuthorID: 2}}},
		names: map[int]string{1: "Ann One", 2: "Bob Two"},
	}
	books := []*database.Book{
		{ID: "column", AuthorID: &one},
		{ID: "stale", AuthorID: &two, Author: &database.Author{ID: 1, Name: "Ann One"}},
		{ID: "credit"},
		{ID: "dangling", AuthorID: &gone},
		{ID: "none"},
		{ID: "unreadable", Author: &database.Author{Name: "Old"}},
	}
	results := make([]CandidateResult, len(books))
	for i, b := range books {
		results[i].Book = BuildCandidateBookInfoNoFiles(b)
	}
	ResolveAuthorNames(store, books, results)
	for i, want := range []string{"Ann One", "Bob Two", "Bob Two", "Bob Two", "", ""} {
		require.Equal(t, want, results[i].Book.Author, books[i].ID)
		require.Equal(t, books[i].ID == "unreadable", results[i].Book.AuthorUnread, books[i].ID)
	}

	ResolveAuthorNames(nil, books[:1], results[:1])
	require.True(t, results[0].Book.AuthorUnread, "no store to ask is not the same as no author")
}

func TestResolveAuthorNames_OtherAuthors(t *testing.T) {
	store := fakeCredits{
		links: map[string][]database.BookAuthor{"same": {{AuthorID: 1}}, "other": {{AuthorID: 2}}},
		names: map[int]string{1: "Ann One", 2: "The Saga"},
	}
	books := []*database.Book{{ID: "same"}, {ID: "other"}, {ID: "unmatched"}}
	results := make([]CandidateResult, len(books))
	for i, b := range books {
		results[i].Book = BuildCandidateBookInfoNoFiles(b)
		results[i].Candidate = &metafetch.MetadataCandidate{Title: "T", Author: "Ann One"}
	}
	results[1].Book.Series = "The Saga"
	results[2].Candidate = nil
	ResolveAuthorNames(store, books, results)
	require.Empty(t, results[0].Book.OtherAuthors)
	require.Equal(t, []metafetch.OtherAuthor{{ID: 2, Name: "The Saga", Drops: "title"}}, results[1].Book.OtherAuthors)
	require.Empty(t, results[2].Book.OtherAuthors)
}
