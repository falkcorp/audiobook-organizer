// file: internal/books/store/create_book_credits_test.go
// version: 1.0.0
// guid: 0e4c9a71-3b58-4d26-8f1a-6a2d9c5e7b13
// last-edited: 2026-12-03

package store

import (
	"encoding/json"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func creditAuthorNames(t *testing.T, s *PebbleStore, bookID string) []string {
	t.Helper()
	rows, err := s.GetBookAuthors(bookID)
	require.NoError(t, err)
	var names []string
	for i, r := range rows {
		require.Equal(t, i, r.Position, "positions are 0..n-1 in order")
		require.Equal(t, bookID, r.BookID)
		a, err := s.GetAuthorByID(r.AuthorID)
		require.NoError(t, err)
		require.NotNil(t, a)
		names = append(names, a.Name)
	}
	return names
}

func cbcAuthor(t *testing.T, s *PebbleStore, name string) *Author {
	t.Helper()
	a, err := s.CreateAuthor(name)
	require.NoError(t, err)
	return a
}

// A book created with an ordered author list and a narrator is credited in
// the same write: both lists exist, in order, the moment CreateBook returns,
// with no SetBookAuthors after it.
func TestCreateBook_WritesOrderedAuthorAndNarratorCredits(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	selina := cbcAuthor(t, s, "Selina Kyle")

	created, err := s.CreateBook(&Book{
		Title:    "Batman: Year One",
		FilePath: "/tmp/cbc-two-authors.m4b",
		AuthorID: &bruce.ID,
		Authors: []BookAuthor{
			{AuthorID: selina.ID, Role: "co-author", Position: 1},
			{AuthorID: bruce.ID, Role: "author", Position: 0},
		},
		Narrator: new("Alfred Pennyworth"),
	})
	require.NoError(t, err)

	require.Equal(t, []string{"Bruce Wayne", "Selina Kyle"}, creditAuthorNames(t, s, created.ID))
	require.Equal(t, []string{"Alfred Pennyworth"}, narratorNamesOf(t, s, created.ID))

	// Same read the ABS mapper makes.
	byBook, err := s.GetAuthorsByBookIDs(t.Context(), []string{created.ID})
	require.NoError(t, err)
	require.Len(t, byBook[created.ID], 2)
	require.Equal(t, "Bruce Wayne", byBook[created.ID][0].Name)
	require.Equal(t, "Selina Kyle", byBook[created.ID][1].Name)

	// The author -> books index lists the book under the co-author too.
	for _, a := range []*Author{bruce, selina} {
		ids, found, ok, err := readCreditAuthorIDs(s.db, created.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, ok)
		require.Contains(t, ids, a.ID)
		got, err := s.GetBooksByAuthorIDCore(a.ID)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, created.ID, got[0].ID)
	}

	// The transient list is not row state: the stored book carries no copy.
	stored, err := s.GetBookByID(created.ID)
	require.NoError(t, err)
	require.Empty(t, stored.Authors)
	raw, closer, err := s.db.Get([]byte("book:" + created.ID))
	require.NoError(t, err)
	defer closer.Close()
	var asMap map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &asMap))
	require.NotContains(t, asMap, "authors")
}

// The prod shape: a creator that sets only AuthorID (the scanner's single-author
// path) gets a one-author credit row at position 0.
func TestCreateBook_AuthorIDAloneIsCredited(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	dick := cbcAuthor(t, s, "Dick Grayson")

	created, err := s.CreateBook(&Book{Title: "Nightwing: Year One", FilePath: "/tmp/cbc-one-author.m4b", AuthorID: &dick.ID})
	require.NoError(t, err)

	rows, err := s.GetBookAuthors(created.ID)
	require.NoError(t, err)
	require.Equal(t, []BookAuthor{{BookID: created.ID, AuthorID: dick.ID, Role: "author", Position: 0}}, rows)
}

// The create path keeps the backfill's refusals: nothing is derived for a
// placeholder, a dangling id, or a snapshot that names someone else, so those
// books stay empty joins for the backfill's review classes instead of being
// credited wrongly.
func TestCreateBook_RefusesToDeriveACreditFromAnUnsafeAuthorID(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	placeholder := cbcAuthor(t, s, "Unknown Author")
	jason := cbcAuthor(t, s, "Jason Todd")
	tim := cbcAuthor(t, s, "Tim Drake")
	dangling := 987654

	cases := map[string]*Book{
		"placeholder":      {Title: "A", FilePath: "/tmp/cbc-ph.m4b", AuthorID: &placeholder.ID},
		"dangling":         {Title: "B", FilePath: "/tmp/cbc-dang.m4b", AuthorID: &dangling},
		"snapshot by id":   {Title: "C", FilePath: "/tmp/cbc-snap-id.m4b", AuthorID: &jason.ID, Author: &Author{ID: tim.ID, Name: tim.Name}},
		"snapshot by name": {Title: "D", FilePath: "/tmp/cbc-snap-name.m4b", AuthorID: &jason.ID, Author: &Author{Name: "Tim Drake"}},
		"no author at all": {Title: "E", FilePath: "/tmp/cbc-none.m4b"},
		"non-positive id":  {Title: "F", FilePath: "/tmp/cbc-zero.m4b", AuthorID: new(0)},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			created, err := s.CreateBook(in)
			require.NoError(t, err)
			rows, err := s.GetBookAuthors(created.ID)
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}

	// A snapshot that names the same author does not block the fill.
	ok, err := s.CreateBook(&Book{Title: "G", FilePath: "/tmp/cbc-snap-same.m4b", AuthorID: &jason.ID, Author: &Author{ID: jason.ID, Name: jason.Name}})
	require.NoError(t, err)
	require.Equal(t, []string{"Jason Todd"}, creditAuthorNames(t, s, ok.ID))
}

// A caller-supplied id that already has a credit row (a restore, a seed) keeps
// it when the caller gave no list: a derived one-author row must not replace
// co-authors. An explicit list replaces it and drops the keys it leaves.
func TestCreateBook_CallerSuppliedIDKeepsAnExistingCreditRow(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	selina := cbcAuthor(t, s, "Selina Kyle")
	harvey := cbcAuthor(t, s, "Harvey Dent")

	const id = "01CBCCALLERSUPPLIEDID00001"
	require.NoError(t, s.SetBookAuthors(id, []BookAuthor{
		{AuthorID: bruce.ID, Role: "author", Position: 0},
		{AuthorID: selina.ID, Role: "co-author", Position: 1},
	}))

	_, err := s.CreateBook(&Book{ID: id, Title: "Batman: Hush", FilePath: "/tmp/cbc-restore.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne", "Selina Kyle"}, creditAuthorNames(t, s, id))

	const id2 = "01CBCCALLERSUPPLIEDID00002"
	require.NoError(t, s.SetBookAuthors(id2, []BookAuthor{
		{AuthorID: bruce.ID, Role: "author", Position: 0},
		{AuthorID: selina.ID, Role: "co-author", Position: 1},
	}))
	_, err = s.CreateBook(&Book{ID: id2, Title: "Batman: Hush 2", FilePath: "/tmp/cbc-restore2.m4b", AuthorID: &harvey.ID,
		Authors: []BookAuthor{{AuthorID: harvey.ID, Role: "author", Position: 0}}})
	require.NoError(t, err)
	require.Equal(t, []string{"Harvey Dent"}, creditAuthorNames(t, s, id2))
	_, closer, err := s.db.Get(authorBooksKey(selina.ID, id2))
	if err == nil {
		closer.Close()
	}
	require.ErrorIs(t, err, pebble.ErrNotFound, "the dropped author's index key is deleted with the old row")
}

// The author -> books index stays trusted when the create credits its own
// AuthorID, and is revoked when it cannot (a refused fill leaves a listable
// book whose AuthorID has no credit).
func TestCreateBook_AuthorBooksTrustFollowsTheStagedCredit(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	placeholder := cbcAuthor(t, s, "Unknown Author")

	s.authorBooksVerifiedThisBoot.Store(true)
	_, err := s.CreateBook(&Book{Title: "Batman: Earth One", FilePath: "/tmp/cbc-trust-ok.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.True(t, s.authorBooksVerifiedThisBoot.Load(), "a credited create must not cost the index its trust")

	_, err = s.CreateBook(&Book{Title: "Batman: Earth Two", FilePath: "/tmp/cbc-trust-bad.m4b", AuthorID: &placeholder.ID})
	require.NoError(t, err)
	require.False(t, s.authorBooksVerifiedThisBoot.Load(), "an uncredited AuthorID must revoke trust")
}
