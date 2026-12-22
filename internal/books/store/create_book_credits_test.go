// file: internal/books/store/create_book_credits_test.go
// guid: 0e4c9a71-3b58-4d26-8f1a-6a2d9c5e7b13

package store

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"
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
	_, err = s.CreateBook(&Book{ID: id2, Title: "Batman: Knightfall", FilePath: "/tmp/cbc-restore2.m4b", AuthorID: &harvey.ID,
		Authors: []BookAuthor{{AuthorID: harvey.ID, Role: "author", Position: 0}}})
	require.NoError(t, err)
	require.Equal(t, []string{"Harvey Dent"}, creditAuthorNames(t, s, id2))
	_, closer, err := s.db.Get(authorBooksKey(selina.ID, id2))
	if err == nil {
		closer.Close()
	}
	require.ErrorIs(t, err, pebble.ErrNotFound, "the dropped author's index key is deleted with the old row")
}

// The author -> books index stays trusted across a create, and lists the book
// also when its AuthorID could not be credited (a refused fill leaves a listable
// book whose AuthorID has no credit, so no key).
func TestCreateBook_AuthorBooksTrustFollowsTheStagedCredit(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	placeholder := cbcAuthor(t, s, "Unknown Author")

	s.authorBooksVerifiedThisBoot.Store(true)
	_, err := s.CreateBook(&Book{Title: "Batman: Earth One", FilePath: "/tmp/cbc-trust-ok.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.True(t, s.authorBooksVerifiedThisBoot.Load(), "a credited create must not cost the index its trust")

	bad, err := s.CreateBook(&Book{Title: "Batman: The Killing Joke", FilePath: "/tmp/cbc-trust-bad.m4b", AuthorID: &placeholder.ID})
	require.NoError(t, err)
	books, trusted, err := s.booksByAuthorIDFromIndex(placeholder.ID)
	require.NoError(t, err)
	require.True(t, trusted)
	require.Len(t, books, 1)
	require.Equal(t, bad.ID, books[0].ID)
}

// The derived fill honours the owner's hands-off rules, through the same
// functions the credits backfill's guard calls (internal/handsoff): Doctor Who
// / Big Finish / Torchwood books by path, series, title,
// publisher, author or narrator. Each is created without a credit row, and a
// neutral book beside it is credited, so the refusal is not the fill being off.
// A file under books/itunes/** is not hands-off (owner, 2026-12-19) and is
// credited like the neutral book.
func TestCreateBook_DerivedFillHoldsTheOwnersHandsOffBooks(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	bf := cbcAuthor(t, s, "Big Finish Productions")
	torch, err := s.CreateSeries("Torchwood", nil)
	require.NoError(t, err)

	cases := map[string]*Book{
		"doctor who title":      {Title: "Doctor Who: The Dark Knight Returns", FilePath: "/tmp/ho-title.m4b", AuthorID: &bruce.ID},
		"doctor who path":       {Title: "The Dark Knight", FilePath: "/lib/Doctor Who/The Dark Knight.m4b", AuthorID: &bruce.ID},
		"torchwood series":      {Title: "The Dark Knight", FilePath: "/tmp/ho-series.m4b", AuthorID: &bruce.ID, SeriesID: &torch.ID},
		"big finish publisher":  {Title: "The Dark Knight", FilePath: "/tmp/ho-pub.m4b", AuthorID: &bruce.ID, Publisher: new("Big Finish Productions")},
		"big finish author":     {Title: "The Dark Knight", FilePath: "/tmp/ho-author.m4b", AuthorID: &bf.ID},
		"big finish narrator":   {Title: "The Dark Knight", FilePath: "/tmp/ho-narr.m4b", AuthorID: &bruce.ID, Narrator: new("Big Finish Productions")},
		"author snapshot named": {Title: "The Dark Knight", FilePath: "/tmp/ho-snap.m4b", AuthorID: &bf.ID, Author: &Author{ID: bf.ID, Name: bf.Name}},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			created, err := s.CreateBook(in)
			require.NoError(t, err)
			rows, err := s.GetBookAuthors(created.ID)
			require.NoError(t, err)
			require.Empty(t, rows, "a hands-off book is left an empty join for the backfill's held classes")
		})
	}

	// An explicit list is the caller's decision, not a derived fill: written
	// as given even on a hands-off book.
	explicit, err := s.CreateBook(&Book{Title: "Doctor Who: The Dark Knight Returns", FilePath: "/tmp/ho-explicit.m4b", AuthorID: &bruce.ID,
		Authors: []BookAuthor{{AuthorID: bruce.ID, Role: "author", Position: 0}}})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne"}, creditAuthorNames(t, s, explicit.ID))

	neutral, err := s.CreateBook(&Book{Title: "The Dark Knight", FilePath: "/tmp/ho-neutral.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne"}, creditAuthorNames(t, s, neutral.ID))

	itunes, err := s.CreateBook(&Book{Title: "The Dark Knight", FilePath: "/lib/Gotham/books/itunes/Dark Knight/Dark Knight.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne"}, creditAuthorNames(t, s, itunes.ID), "an iTunes book is credited like any other")
}

// A person's lock on the author field holds the derived fill; a repair's bare
// lock does not (the backfill's rule). Locks exist only for a caller-supplied
// id, since a minted id has no state.
func TestCreateBook_DerivedFillHoldsAPersonLockedAuthorField(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")

	const locked, repairLocked = "01CBCLOCKEDAUTHORFIELD0001", "01CBCREPAIRLOCKEDFIELD00001"
	require.NoError(t, s.UpsertMetadataFieldState(&MetadataFieldState{BookID: locked, Field: FieldKeyAuthorName, OverrideLocked: true}))
	require.NoError(t, s.UpsertMetadataFieldState(&MetadataFieldState{BookID: repairLocked, Field: FieldKeyAuthorName, OverrideLocked: true, LockSource: RepairLockSource("op-1")}))

	_, err := s.CreateBook(&Book{ID: locked, Title: "Batman: Year Three", FilePath: "/tmp/cbc-locked.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	rows, err := s.GetBookAuthors(locked)
	require.NoError(t, err)
	require.Empty(t, rows, "a person-locked author field is not filled")

	_, err = s.CreateBook(&Book{ID: repairLocked, Title: "Batman: The Long Halloween", FilePath: "/tmp/cbc-repair-locked.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne"}, creditAuthorNames(t, s, repairLocked), "a repair's bare lock does not hold the fill")
}

// A read the fill needs that fails refuses the fill and warns; it must not fail
// the create, which succeeded before the credit row was staged here. An
// undecodable author row is the failing read.
func TestCreateBook_AnUnreadableAuthorRowRefusesTheFillNotTheCreate(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	require.NoError(t, s.db.Set([]byte("author:"+strconv.Itoa(bruce.ID)), []byte("{not json"), pebble.Sync))

	created, err := s.CreateBook(&Book{Title: "Batman: Dark Victory", FilePath: "/tmp/cbc-bad-author.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err, "an author the fill cannot read must not block the book")
	require.NotNil(t, created)
	rows, err := s.GetBookAuthors(created.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
	got, err := s.GetBookByID(created.ID)
	require.NoError(t, err)
	require.NotNil(t, got, "the book row was written")
}

// NoDerivedCredit is how a book derived from another says "credit what my
// source holds, which is nothing": CreateBook must not fall back to crediting
// AuthorID. An explicit list still wins, and a stored row under a
// caller-supplied id is left alone.
func TestCreateBook_NoDerivedCreditSuppressesTheOneAuthorFill(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	selina := cbcAuthor(t, s, "Selina Kyle")

	created, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/tmp/cbc-nodf.m4b", AuthorID: &bruce.ID, NoDerivedCredit: true})
	require.NoError(t, err)
	require.Empty(t, creditAuthorNames(t, s, created.ID), "no list and NoDerivedCredit: nobody is credited")

	// Without the flag the same book is credited its AuthorID.
	plain, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/tmp/cbc-plain.m4b", AuthorID: &bruce.ID})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne"}, creditAuthorNames(t, s, plain.ID))

	// An explicit list is written as given; the flag does not drop it.
	listed, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/tmp/cbc-listed.m4b", AuthorID: &bruce.ID, NoDerivedCredit: true,
		Authors: []BookAuthor{{AuthorID: bruce.ID, Role: "author", Position: 0}, {AuthorID: selina.ID, Role: "co-author", Position: 1}}})
	require.NoError(t, err)
	require.Equal(t, []string{"Bruce Wayne", "Selina Kyle"}, creditAuthorNames(t, s, listed.ID))

	// A stored row under a caller-supplied id survives a flagged create.
	const id = "01CBCNODERIVEDCREDIT00001"
	require.NoError(t, s.SetBookAuthors(id, []BookAuthor{{AuthorID: selina.ID, Role: "author", Position: 0}}))
	_, err = s.CreateBook(&Book{ID: id, Title: "Batman: Hush", FilePath: "/tmp/cbc-nodf-restore.m4b", AuthorID: &bruce.ID, NoDerivedCredit: true})
	require.NoError(t, err)
	require.Equal(t, []string{"Selina Kyle"}, creditAuthorNames(t, s, id))

	// The flag is an input, never stored: a read back carries none.
	got, err := s.GetBookByID(created.ID)
	require.NoError(t, err)
	require.False(t, got.NoDerivedCredit)
}

// A derived create returns, and writes through to memdb, the book as stored:
// the credit rows it wrote stamped with the new id, and no NoDerivedCredit
// directive (an input, never state). Before, the memdb row and the returned
// book kept the caller's list with BookID "" and NoDerivedCredit=true.
func TestCreateBook_DerivedCreateReturnsAndMirrorsWhatWasWritten(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	s.WaitForWarmup()
	require.True(t, s.IsMemReady(), "memdb must be live or the memdb half of this test proves nothing")

	listed, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/tmp/cbc-mirror-listed.m4b", AuthorID: &bruce.ID, NoDerivedCredit: true,
		Authors: []BookAuthor{{AuthorID: bruce.ID, Role: "author", Position: 0}}})
	require.NoError(t, err)
	want := []BookAuthor{{BookID: listed.ID, AuthorID: bruce.ID, Role: "author", Position: 0}}
	require.False(t, listed.NoDerivedCredit)
	require.Equal(t, want, listed.Authors, "the returned book carries the rows written, stamped with the new id")

	inMem, err := s.mem().GetBooksByAuthorIDAllVersions(bruce.ID, 0, 0)
	require.NoError(t, err)
	var found *Book
	for i := range inMem {
		if inMem[i].ID == listed.ID {
			found = &inMem[i]
		}
	}
	require.NotNil(t, found, "the created book is listed in memdb")
	require.False(t, found.NoDerivedCredit)
	require.Equal(t, want, found.Authors)

	// No list and NoDerivedCredit: nothing is written, so no Authors either.
	none, err := s.CreateBook(&Book{Title: "Batman: Hush", FilePath: "/tmp/cbc-mirror-none.m4b", AuthorID: &bruce.ID, NoDerivedCredit: true})
	require.NoError(t, err)
	require.False(t, none.NoDerivedCredit)
	require.Empty(t, none.Authors)
}

// creditRowReadFails fails the read of any key, as a Pebble I/O error would.
type creditRowReadFails struct{ gatedReader }

func (creditRowReadFails) Get([]byte) ([]byte, io.Closer, error) {
	return nil, nil, errors.New("pebble: i/o error")
}

// A stored credit row that cannot be read (an I/O error, not a missing or
// undecodable row) is handled by what the create was going to do with it. A
// credit the create only DERIVES is refused with a warning and never fails the
// create: that is the promise createBookAuthorCredits makes. An explicit list
// needs the old row's author ids to retire its author -> books keys, so
// writing it without them would leave stale keys behind: that create fails. A
// create that writes nothing (NoDerivedCredit, no list) does not read the row.
func TestCreateBookAuthorCredits_UnreadableStoredRow(t *testing.T) {
	s := newNarratorSyncTestStore(t)
	bruce := cbcAuthor(t, s, "Bruce Wayne")
	const id = "01CBCUNREADABLEROW000001"
	failing := creditRowReadFails{s.db}

	derived, err := s.createBookAuthorCredits(failing, &Book{ID: id, Title: "Batman: Hush", AuthorID: &bruce.ID}, false)
	require.NoError(t, err, "a derived credit never fails the create")
	require.Empty(t, derived.rows, "the fill is refused when the stored row cannot be read")

	_, err = s.createBookAuthorCredits(failing, &Book{ID: id, Title: "Batman: Hush", AuthorID: &bruce.ID,
		Authors: []BookAuthor{{AuthorID: bruce.ID, Role: "author", Position: 0}}}, false)
	require.ErrorContains(t, err, "read book_authors of "+id, "an explicit list cannot be written without the old row")

	none, err := s.createBookAuthorCredits(failing, &Book{ID: id, Title: "Batman: Hush", AuthorID: &bruce.ID, NoDerivedCredit: true}, false)
	require.NoError(t, err)
	require.Empty(t, none.rows)

	// And the same derived create against the real reader still fills.
	filled, err := s.createBookAuthorCredits(s.db, &Book{ID: id, Title: "Batman: Hush", AuthorID: &bruce.ID}, false)
	require.NoError(t, err)
	require.Len(t, filled.rows, 1)
}
