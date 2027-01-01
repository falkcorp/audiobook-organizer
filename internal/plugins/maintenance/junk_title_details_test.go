// file: internal/plugins/maintenance/junk_title_details_test.go
// guid: 13746e3c-09cc-4ea3-b3f6-0a695924d185

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// wrongBook adds a book that carries another book's details in every field a
// details list may name.
func (c *chapterFixture) wrongBook(dir string) string {
	c.t.Helper()
	author, err := c.st.CreateAuthor("Erik Larson")
	require.NoError(c.t, err)
	reader, err := c.st.CreateNarrator("Will Patton")
	require.NoError(c.t, err)
	series, err := c.st.CreateSeries("Civil War Stories", nil)
	require.NoError(c.t, err)
	seq, year, runtime, count, rating := 3, 2024, 1041, 5120, 4.6
	b, err := c.st.CreateBook(&database.Book{Title: "The Demon of Unrest", FilePath: dir, Format: "mp3",
		AuthorID: &author.ID, SeriesID: &series.ID, SeriesSequence: &seq})
	require.NoError(c.t, err)
	require.NoError(c.t, c.st.SetBookAuthors(b.ID, []database.BookAuthor{{BookID: b.ID, AuthorID: author.ID, Role: "author"}}))
	str := func(s string) *string { return &s }
	_, err = c.st.ModifyBook(b.ID, func(b *database.Book) error {
		b.Narrator, b.NarratorsJSON = str("Will Patton"), str(`["Will Patton"]`)
		b.Description, b.Publisher, b.Language, b.Genre = str("A saga of hubris."), str("Random House Audio"), str("english"), str("History")
		b.ASIN, b.ISBN13, b.CoverURL = str("B0CJ4B5W1K"), str("9780593861882"), str("/covers/demon.jpg")
		b.AudiobookReleaseYear, b.PrintYear, b.AudibleRuntimeMin = &year, &year, &runtime
		b.MetadataSource, b.MetadataSourceHash, b.MetadataReviewStatus = str("audible"), str("abc123"), str("matched")
		b.AudibleRatingOverall, b.AudibleRatingCount = &rating, &count
		return nil
	})
	require.NoError(c.t, err)
	require.NoError(c.t, c.st.SetBookNarrators(b.ID, []database.BookNarrator{{BookID: b.ID, NarratorID: reader.ID, Role: "narrator"}}))
	return b.ID
}

type bookState struct {
	book      database.Book
	authors   []database.BookAuthor
	narrators []database.BookNarrator
}

func (c *chapterFixture) state(id string) bookState {
	c.t.Helper()
	b, err := c.st.GetBookByID(id)
	require.NoError(c.t, err)
	s := bookState{book: *b}
	s.book.UpdatedAt = nil
	s.authors, err = c.st.GetBookAuthors(id)
	require.NoError(c.t, err)
	s.narrators, err = c.st.GetBookNarrators(id)
	require.NoError(c.t, err)
	return s
}

func (c *chapterFixture) planDetails(list ...givenDetails) *repairs.PlanResult {
	c.t.Helper()
	raw, err := json.Marshal(junkTitleParams{Details: list})
	require.NoError(c.t, err)
	res, err := repairrun.Plan(context.Background(), c.f, raw, repairrun.Deps{Guard: c.st})
	require.NoError(c.t, err)
	return res
}

func (c *chapterFixture) applyDetails(res *repairs.PlanResult, opID string, ids ...string) *repairs.ApplyResult {
	c.t.Helper()
	plan := roundTripPlan(c.t, res)
	w := repairs.NewWriter(c.st, c.st, c.f.ID(), "bulk_update", "repairs-").
		WithJournal(c.st, c.st, opID).WithFieldStates(c.st).WithCredits(c.st)
	out, err := repairrun.Apply(context.Background(), c.f, &plan, "plan-1", ids, repairrun.Deps{Guard: c.st, OpID: opID, Writer: w})
	require.NoError(c.t, err)
	return out
}

func wrongBookFields() []givenDetail {
	return []givenDetail{
		{"title", "The Demon of Unrest", "The Demon Awakens", nil, false},
		{"narrator", "Will Patton", "", nil, false},
		{"description", "A saga of hubris.", "", nil, false},
		{"publisher", "Random House Audio", "Fantastic Audio", nil, false},
		{"genre", "History", "", nil, false},
		{"asin", "B0CJ4B5W1K", "", nil, false},
		{"isbn13", "9780593861882", "", nil, false},
		{"cover_url", "/covers/demon.jpg", "", nil, false},
		{"series", "Civil War Stories", "", nil, false},
		{"audiobook_release_year", "2024", "", nil, false},
		{"print_year", "2024", "1997", nil, false},
		{"metadata_source", "audible", "", nil, false},
		{"metadata_source_hash", "abc123", "", nil, false},
		{"metadata_review_status", "matched", "", nil, false},
		{"audible_rating_overall", "4.6", "", nil, false},
		{"audible_rating_count", "5120", "", nil, false},
	}
}

// Every listed field changes in one write, nothing else does, a book with
// iTunes files included, and the operation's revert puts all of it back.
func TestJunkTitleFixer_GivenDetails(t *testing.T) {
	c := newChapterFixture(t)
	id := c.wrongBook("/mnt/data/books/itunes/Demon")
	before := c.state(id)

	res := c.planDetails(givenDetails{BookID: id, Fields: wrongBookFields()})
	require.Len(t, res.Rows, 1)
	require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
	require.Equal(t, before, c.state(id), "a preview writes nothing")

	out := c.applyDetails(res, "op-details", id)
	require.Equal(t, 1, out.Applied, "outcomes %v", out.ByOutcome)
	after := c.state(id)
	require.Empty(t, after.narrators, "players read the credit list before the column")
	require.Equal(t, before.authors, after.authors)

	want := before.book
	year := 1997
	pub := "Fantastic Audio"
	want.Title, want.Publisher, want.PrintYear = "The Demon Awakens", &pub, &year
	want.Narrator, want.NarratorsJSON, want.Genre, want.ASIN, want.ISBN13, want.CoverURL = nil, nil, nil, nil, nil, nil
	want.SeriesID, want.SeriesSequence, want.AudiobookReleaseYear = nil, nil, nil
	want.MetadataSource, want.MetadataSourceHash, want.MetadataReviewStatus = nil, nil, nil
	want.AudibleRatingOverall, want.AudibleRatingCount = nil, nil
	if d := after.book.Description; d != nil {
		require.Empty(t, *d)
	}
	want.Description = after.book.Description
	require.Equal(t, 1041, *after.book.AudibleRuntimeMin, "the stored length goes only when it is listed")
	require.Equal(t, want, after.book)

	locked, err := database.LockedUserFields(c.st, id)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"title": true, "publisher": true}, locked, "a value given is locked, a cleared field stays open to the right match")

	rev, err := audiobooks.NewRevertService(c.st).RevertOperation("op-details")
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "%+v", rev)
	undone := c.state(id)
	require.NotNil(t, undone.book.MetadataUpdatedAt, "the undo leaves the file's tags to be written again")
	undone.book.MetadataUpdatedAt = before.book.MetadataUpdatedAt
	require.Equal(t, before, undone)
	locked, err = database.LockedUserFields(c.st, id)
	require.NoError(t, err)
	require.Empty(t, locked)
}

// The stored Audible length is a field like any other, once it is listed.
func TestJunkTitleFixer_GivenDetailsRuntime(t *testing.T) {
	c := newChapterFixture(t)
	id := c.wrongBook("/lib/A/Demon")
	before := c.state(id)
	res := c.planDetails(givenDetails{BookID: id, Fields: []givenDetail{{"audible_runtime_min", "1041", "", nil, false}}})
	require.Equal(t, 1, c.applyDetails(res, "op-runtime", id).Applied)
	require.Nil(t, c.state(id).book.AudibleRuntimeMin)
	_, err := audiobooks.NewRevertService(c.st).RevertOperation("op-runtime")
	require.NoError(t, err)
	require.Equal(t, before, c.state(id))
}

// A book is written whole or not at all: one value that moved, one field a
// person locked, a book that is gone or a franchise the owner fixes by hand
// holds it.
func TestJunkTitleFixer_GivenDetailsHolds(t *testing.T) {
	c := newChapterFixture(t)
	fields := []givenDetail{{"asin", "B0CJ4B5W1K", "", nil, false}, {"publisher", "Random House Audio", "", nil, false}}
	list := func(id string) givenDetails { return givenDetails{BookID: id, Fields: fields} }
	moved, locked, who, done, late := c.wrongBook("/lib/A/1"), c.wrongBook("/lib/A/2"), c.wrongBook("/lib/Big Finish/3"),
		c.wrongBook("/lib/A/4"), c.wrongBook("/lib/A/5")
	other := "Penguin"
	_, err := c.st.ModifyBook(moved, func(b *database.Book) error { b.Publisher = &other; return nil })
	require.NoError(t, err)
	require.NoError(t, c.st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked, Field: "publisher", OverrideLocked: true}))
	_, err = c.st.ModifyBook(done, func(b *database.Book) error { b.ASIN, b.Publisher = nil, nil; return nil })
	require.NoError(t, err)

	res := c.planDetails(list(moved), list(locked), list(who), list(done), list(late), list("nope"))
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{moved: junkSkipTitleMoved, locked: junkSkipUserLocked, who: repairs.SkipOwnerManual,
		done: junkSkipNotJunk, late: "", "nope": junkSkipGone}, skipped)

	// Changed or locked between the preview and the apply.
	_, err = c.st.ModifyBook(late, func(b *database.Book) error { b.Publisher = &other; return nil })
	require.NoError(t, err)
	before := c.state(late)
	require.Zero(t, c.applyDetails(res, "op-late", late).Applied)
	require.Equal(t, before, c.state(late))
}

func TestParseGivenDetails(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", `{"details":[]}`} {
		got, err := parseGivenDetails(json.RawMessage(raw))
		require.NoError(t, err, raw)
		require.Empty(t, got, raw)
	}
	one := func(field, from, to string) string {
		b, _ := json.Marshal(junkTitleParams{Details: []givenDetails{{BookID: "a", Fields: []givenDetail{{Field: field, From: from, To: to}}}}})
		return string(b)
	}
	for name, raw := range map[string]string{
		"with titles":     `{"titles":[{"book_id":"a","from":"1 - B","to":"B"}],"details":[{"book_id":"a","fields":[{"field":"asin","from":"x","to":""}]}]}`,
		"no book":         `{"details":[{"fields":[{"field":"asin","from":"x"}]}]}`,
		"no fields":       `{"details":[{"book_id":"a","fields":[]}]}`,
		"unknown field":   one("file_path", "/a", ""),
		"no change":       one("asin", "x", "x"),
		"field twice":     `{"details":[{"book_id":"a","fields":[{"field":"asin","from":"x"},{"field":"asin","from":"y"}]}]}`,
		"book twice":      `{"details":[{"book_id":"a","fields":[{"field":"asin","from":"x"}]},{"book_id":"a","fields":[{"field":"genre","from":"y"}]}]}`,
		"empty title":     one("title", "Demon", ""),
		"junk title":      one("title", "Demon", "Track 01"),
		"set a hash":      one("metadata_source_hash", "", "abc"),
		"no narrator":     one("narrator", "", "read by narrator"),
		"junk series":     one("series", "A", "Books"),
		"number alone":    `{"details":[{"book_id":"a","fields":[{"field":"series","from":"A","to":"","number":2}]}]}`,
		"number on genre": `{"details":[{"book_id":"a","fields":[{"field":"genre","from":"A","to":"B","number":2}]}]}`,
		"lock an edition": `{"details":[{"book_id":"a","fields":[{"field":"edition","from":"A","to":"","lock":true}]}]}`,
		"set a cover":     one("cover_url", "", "/x.jpg"),
		"bad asin":        one("asin", "x", "not one"),
		"bad isbn":        one("isbn13", "x", "9780593861883"),
		"year not number": one("print_year", "2024", "MCMXCVII"),
	} {
		_, err := parseGivenDetails(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}

// A field a list can change is one the revert can put back.
func TestGivenDetailFields_AreRevertable(t *testing.T) {
	for field := range givenDetailFields {
		if field == detailNarrator || field == detailSeries {
			continue // a credits row, and series_id with series_sequence
		}
		require.True(t, undo.IsRevertableBookField(field), field)
	}
}

// revertDetails undoes an apply and expects the book as before it, unlocked.
func (c *chapterFixture) revertDetails(opID, id string, before bookState) {
	c.t.Helper()
	rev, err := audiobooks.NewRevertService(c.st).RevertOperation(opID)
	require.NoError(c.t, err)
	require.Zero(c.t, rev.Failed, "%+v", rev)
	undone := c.state(id)
	undone.book.MetadataUpdatedAt = before.book.MetadataUpdatedAt
	require.Equal(c.t, before, undone)
	locked, err := database.LockedUserFields(c.st, id)
	require.NoError(c.t, err)
	require.Empty(c.t, locked)
}

// A list can name the right series and readers. The left series survives the
// cleanups until the undo, another author's series of the same name is not
// joined, and a rescan finds every written field locked.
func TestJunkTitleFixer_GivenDetailsSetSeriesAndNarrators(t *testing.T) {
	c := newChapterFixture(t)
	id := c.wrongBook("/lib/A/Demon")
	before := c.state(id)
	other, err := c.st.CreateAuthor("Somebody Else")
	require.NoError(t, err)
	foreign, err := c.st.CreateSeries("The DemonWars Saga", &other.ID)
	require.NoError(t, err)

	number := 1
	res := c.planDetails(givenDetails{BookID: id, Fields: []givenDetail{
		{Field: "series", From: "Civil War Stories", To: "The DemonWars Saga", Number: &number},
		{Field: "narrator", From: "Will Patton", To: "Tim Gerard Reynolds & Will Patton"},
	}})
	require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
	require.Equal(t, "3", res.Rows[0].Current["series_position"])
	require.Equal(t, []string{"the book goes to a new series row"}, res.Rows[0].Evidence)
	require.Equal(t, "1", res.Rows[0].Proposed["series_position"])
	require.Equal(t, before, c.state(id), "a preview writes nothing")
	require.Equal(t, 1, c.applyDetails(res, "op-set", id).Applied)

	after := c.state(id)
	require.NotEqual(t, foreign.ID, *after.book.SeriesID, "two authors' series of one name stay two")
	s, err := c.st.GetSeriesByID(*after.book.SeriesID)
	require.NoError(t, err)
	require.Equal(t, "The DemonWars Saga", s.Name)
	require.Equal(t, before.book.AuthorID, s.AuthorID)
	require.Equal(t, 1, *after.book.SeriesSequence)
	require.Equal(t, "Tim Gerard Reynolds & Will Patton", *after.book.Narrator)
	require.Nil(t, after.book.NarratorsJSON)
	require.Len(t, after.narrators, 2)
	require.Equal(t, before.narrators[0].NarratorID, after.narrators[1].NarratorID, "a known reader is not created twice")
	require.Equal(t, before.authors, after.authors)
	require.Nil(t, after.book.MetadataUpdatedAt, "nothing is queued for the tag writer")
	locked, err := database.LockedUserFields(c.st, id)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"series_name": true, "series_position": true, "narrator": true}, locked)

	require.ErrorIs(t, c.st.DeleteSeries(*before.book.SeriesID), database.ErrSeriesHeld)
	c.revertDetails("op-set", id, before)
}

// A list that keeps the series and gives the number leaves the book on its row,
// though the row names the author the book had before, and makes no second row.
func TestJunkTitleFixer_GivenDetailsNumberKeepsTheRow(t *testing.T) {
	c := newChapterFixture(t)
	id := c.wrongBook("/lib/A/Demon")
	old, err := c.st.CreateAuthor("Wrong Author")
	require.NoError(t, err)
	row, err := c.st.CreateSeries("Main Range", &old.ID)
	require.NoError(t, err)
	_, err = c.st.ModifyBook(id, func(b *database.Book) error { b.SeriesID, b.SeriesSequence = &row.ID, nil; return nil })
	require.NoError(t, err)
	rows, err := c.st.GetAllSeries()
	require.NoError(t, err)

	before, n := c.state(id), 22
	res := c.planDetails(givenDetails{BookID: id, Fields: []givenDetail{{"series", "Main Range", "Main Range", &n, false}}})
	require.Empty(t, res.Rows[0].Skipped)
	require.Equal(t, 1, c.applyDetails(res, "op-number", id).Applied)
	got := c.state(id).book
	require.Equal(t, row.ID, *got.SeriesID)
	require.Equal(t, 22, *got.SeriesSequence)
	after, err := c.st.GetAllSeries()
	require.NoError(t, err)
	require.Len(t, after, len(rows))

	rev, err := audiobooks.NewRevertService(c.st).RevertOperation("op-number")
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Nil(t, c.state(id).book.SeriesSequence)
	require.Equal(t, before.book.SeriesID, c.state(id).book.SeriesID)
}

// Emptying a series with lock keeps it empty; without a number the old one goes
// when the series changes; a new spelling of the same series is a rename, which
// a list of books cannot make.
func TestJunkTitleFixer_GivenDetailsSeriesShapes(t *testing.T) {
	c := newChapterFixture(t)
	from := "Civil War Stories"
	one := func(id string, d givenDetail) givenDetails { return givenDetails{BookID: id, Fields: []givenDetail{d}} }
	empty, noNumber, renumber, respell := c.wrongBook("/lib/A/1"), c.wrongBook("/lib/A/2"), c.wrongBook("/lib/A/3"), c.wrongBook("/lib/A/4")
	five, three := 5, 3
	res := c.planDetails(
		one(empty, givenDetail{Field: "series", From: from, Lock: true}),
		one(noNumber, givenDetail{Field: "series", From: from, To: "DemonWars"}),
		one(renumber, givenDetail{Field: "series", From: from, To: from, Number: &five}),
		one(respell, givenDetail{Field: "series", From: from, To: "civil war stories", Number: &three}),
	)
	require.Equal(t, junkSkipNeedsManual, res.Rows[3].Skipped)
	before := map[string]bookState{empty: c.state(empty), noNumber: c.state(noNumber), renumber: c.state(renumber)}
	require.Equal(t, 3, c.applyDetails(res, "op-shapes", empty, noNumber, renumber).Applied)

	require.Nil(t, c.state(empty).book.SeriesID)
	locked, err := database.LockedUserFields(c.st, empty)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"series_name": true, "series_position": true}, locked)
	require.NotNil(t, c.state(noNumber).book.SeriesID)
	require.Nil(t, c.state(noNumber).book.SeriesSequence)
	require.Equal(t, before[renumber].book.SeriesID, c.state(renumber).book.SeriesID)
	require.Equal(t, 5, *c.state(renumber).book.SeriesSequence)

	_, err = audiobooks.NewRevertService(c.st).RevertOperation("op-shapes")
	require.NoError(t, err)
	for id, b := range before {
		now := c.state(id)
		now.book.MetadataUpdatedAt = b.book.MetadataUpdatedAt
		require.Equal(t, b, now)
	}
}
