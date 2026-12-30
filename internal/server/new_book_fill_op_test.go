// file: internal/server/new_book_fill_op_test.go
// guid: d5107db7-54c4-4aba-a07a-f8849b351a50

package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

func TestPickNewBooks(t *testing.T) {
	now := time.Date(2030, 3, 4, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { return new(now.Add(-d)) }
	day := 24 * time.Hour
	books := []database.BookCore{
		{ID: "newest", CreatedAt: ago(time.Hour)},
		{ID: "older", CreatedAt: ago(3 * day)},
		{ID: "too-old", CreatedAt: ago(15 * day)},
		// A row made again from an earlier row is as old as the book.
		{ID: "re-created", CreatedAt: ago(time.Hour), AddedAt: ago(90 * day)},
		{ID: "undated"},
		{ID: "trashed", CreatedAt: ago(time.Hour), MarkedForDeletion: new(true)},
		{ID: "merged", CreatedAt: ago(time.Hour), MergedIntoBookID: new("older")},
		{ID: "hidden-copy", CreatedAt: ago(time.Hour), IsPrimaryVersion: new(false)},
		{ID: "matched", CreatedAt: ago(time.Hour), MetadataReviewStatus: new("matched")},
		{ID: "no-match", CreatedAt: ago(time.Hour), MetadataReviewStatus: new("no_match")},
	}
	require.Equal(t, []string{"older", "newest"}, pickNewBooks(books, now, false))
	require.Greater(t, len(pickNewBooks(books, now, true)), 2, "all_ages takes the old ones too")
}

type fakeFillLibrary struct {
	history []database.MetadataChangeRecord
	err     error
}

func (f fakeFillLibrary) GetAllBooksCore(int, int) ([]database.BookCore, error) { return nil, nil }
func (f fakeFillLibrary) GetBookChangeHistory(string, int) ([]database.MetadataChangeRecord, error) {
	return f.history, f.err
}

func TestNewBookFill_Judge(t *testing.T) {
	good := metafetch.MetadataCandidate{Title: "Tehanu", Author: "Ursula Le Guin", Narrator: "Jenny Sterlin",
		DurationSec: 36000, Score: 1.2, ASIN: "B00TEST001", Source: "Audible"}
	with := func(edit func(*metafetch.MetadataCandidate)) metafetch.MetadataCandidate {
		c := good
		edit(&c)
		return c
	}
	for _, tc := range []struct {
		name   string
		cands  []metafetch.MetadataCandidate
		book   func(*database.Book)
		lib    fakeFillLibrary
		others func(fakeBooks)
		want   string
	}{
		{name: "title, author and length agree", cands: []metafetch.MetadataCandidate{good}},
		{name: "nothing saved", want: applySkipNoCachedCandidates},
		{name: "already matched", cands: []metafetch.MetadataCandidate{good},
			book: func(b *database.Book) { b.MetadataReviewStatus = new("matched") }, want: applySkipAlreadyApplied},
		{name: "another book", cands: []metafetch.MetadataCandidate{with(func(c *metafetch.MetadataCandidate) { c.Title = "Children of Ruin" })},
			want: applygate.ReasonTitleDisagrees},
		{name: "the match has no length", cands: []metafetch.MetadataCandidate{with(func(c *metafetch.MetadataCandidate) { c.DurationSec = 0 })},
			want: newBookFillNotConfirmed},
		{name: "six minutes longer", cands: []metafetch.MetadataCandidate{with(func(c *metafetch.MetadataCandidate) { c.DurationSec += 6 * 60 })},
			want: newBookFillLength},
		{name: "abridged", cands: []metafetch.MetadataCandidate{with(func(c *metafetch.MetadataCandidate) { c.Abridged = new(true) })},
			want: newBookFillAbridged},
		{name: "another narrator", cands: []metafetch.MetadataCandidate{good},
			book: func(b *database.Book) { b.Narrator = new("Someone Else") }, want: newBookFillNarrator},
		{name: "a narrator that is a placeholder", cands: []metafetch.MetadataCandidate{good},
			book: func(b *database.Book) { b.Narrator = new("Unknown") }},
		{name: "a second reading of the same length", cands: []metafetch.MetadataCandidate{good,
			with(func(c *metafetch.MetadataCandidate) { c.Narrator, c.ASIN = "Someone Else", "B00TEST002" })},
			want: newBookFillOtherEdition},
		{name: "a second reading of another length", cands: []metafetch.MetadataCandidate{good,
			with(func(c *metafetch.MetadataCandidate) { c.Narrator, c.DurationSec = "Someone Else", 30000 })}},
		{name: "a person undid the fill", cands: []metafetch.MetadataCandidate{good},
			lib: fakeFillLibrary{history: []database.MetadataChangeRecord{{Source: newBookFillSource}}}, want: newBookFillFilledBefore},
		{name: "history unreadable", cands: []metafetch.MetadataCandidate{good}, lib: fakeFillLibrary{err: errors.New("disk")}, want: newBookFillHistoryUnknown},
		{name: "another book holds the record", cands: []metafetch.MetadataCandidate{good},
			others: func(f fakeBooks) {
				f["b2"] = &database.Book{ID: "b2", Title: "Other", FilePath: "/lib/x/Other/Other.m4b", ASIN: new("B00TEST001")}
			}, want: newBookFillRecordInUse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := &database.Book{ID: "b1", Title: "Tehanu", Duration: new(36000), FilePath: "/lib/Ursula Le Guin/Tehanu/Tehanu.m4b"}
			if tc.book != nil {
				tc.book(book)
			}
			books := fakeBooks{"b1": book}
			if tc.others != nil {
				tc.others(books)
			}
			svc := &fakeApplySvc{}
			for _, c := range tc.cands {
				svc.candidates = append(svc.candidates, candidateJSON(t, c)...)
			}
			f := &newBookFills{svc: svc, books: books, lib: tc.lib}
			d := f.judge("b1", applygate.NewClaimIndex())
			require.Equal(t, tc.want, d.Reason, "%s", d.Detail)
		})
	}
}

// directFills is the head's writer without the run's gate.
type directFills struct {
	newBookFillHead
	fills int
}

func (d *directFills) FillNewBook(ctx context.Context, f *newBookFills, n newBookFillDecision, claims *applygate.ClaimIndex) (newBookFillDecision, error) {
	d.fills++
	return f.fill(ctx, n, claims)
}

// The whole run on a real store: a preview writes nothing, a live run fills only
// blank details, and an undone fill is not made again.
func TestNewBookFill_RealStore(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	store := s.storeForWiring()
	author, err := store.CreateAuthor("Ursula Le Guin")
	require.NoError(t, err)
	book, err := store.CreateBook(&database.Book{Title: "Tehanu", AuthorID: &author.ID, FilePath: "/lib/Ursula Le Guin/Tehanu/Tehanu.m4b",
		Duration: new(36000), Publisher: new("Kept Press")})
	require.NoError(t, err)
	mfs := metafetch.NewService(store)
	mfs.SetOverrideSources([]metadata.MetadataSource{&countingSource{name: "Audible", results: []metadata.BookMetadata{{
		Title: "Tehanu", Author: "Ursula Le Guin", Narrator: "Jenny Sterlin", Publisher: "Another Press", Description: "Tenar takes in a burned child.",
		ASIN: "B00TEST001", Series: "Earthsea", SeriesPosition: "4", DurationSec: 36030, Language: "english"}}}})
	s.metadataFetchService = mfs
	_, err = s.RefetchMetadataCandidates(t.Context(), book.ID)
	require.NoError(t, err)

	pool := func(ctx context.Context, n int, _ t7ItemsOptions, fn func(context.Context, int) error) error {
		for i := range n {
			if err := fn(ctx, i); err != nil {
				return err
			}
		}
		return nil
	}
	run := func(live bool) (newBookFillResult, int, int) {
		w := &directFills{newBookFillHead: newBookFillHead{s}}
		points := 0
		var res newBookFillResult
		env := newBookFillEnv{t7Env: t7Env{Live: live, Items: pool, Summary: func(string) {}}, Read: pool, Writer: w, Now: time.Now(), Point: func() { points++ },
			StandDown: func(context.Context, string) (t7Hold, error) {
				return t7Hold{Check: func(context.Context) error { return nil }, Finish: func(err error) error { return err }}, nil
			}}
		require.NoError(t, newBookFillCore(t.Context(), newBookFillParams{}, env, &res))
		return res, w.fills, points
	}

	res, fills, points := run(false)
	require.Equal(t, 1, res.Filled, "%+v", res.Books)
	require.Zero(t, fills+points, "a preview writes nothing")
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Nil(t, after.Description)

	res, fills, points = run(true)
	require.Equal(t, []int{1, 1, 1}, []int{res.Filled, fills, points}, "%+v", res.Books)
	after, err = store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, after.Description)
	require.Equal(t, "Tenar takes in a burned child.", *after.Description)
	require.Equal(t, "Jenny Sterlin", *after.Narrator)
	require.Equal(t, "Kept Press", *after.Publisher, "a filled field stays")
	require.Equal(t, book.FilePath, after.FilePath)
	require.Equal(t, "B00TEST001", *after.ASIN)
	require.Nil(t, after.SeriesID)
	require.Equal(t, "matched", *after.MetadataReviewStatus)

	res, _, points = run(true)
	require.Empty(t, res.Books, "a filled book is not new any more")
	require.Zero(t, points, "no restore point for a run with nothing to write")

	_, err = mfs.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	after, err = store.GetBookByID(book.ID)
	require.NoError(t, err)
	if after.Description != nil {
		require.Empty(t, *after.Description, "undone")
	}
	res, fills, _ = run(true)
	require.Zero(t, fills)
	// The undo took the ASIN away again, which marks the saved match out of date.
	require.Equal(t, map[string]int{applygate.ReasonIdentityStale: 1}, res.Left)
}

// Every field a match can carry is filled, or left out with a reason.
func TestNewBookFill_EveryFieldIsDecided(t *testing.T) {
	known := map[string]bool{}
	for _, f := range metafetch.ApplyFields {
		known[f.Key] = true
		reason, left := newBookNotFilled[f.Key]
		require.NotEqual(t, slices.Contains(newBookFillFields, f.Key), left, "%s must be in exactly one of newBookFillFields and newBookNotFilled", f.Key)
		if left {
			require.NotEmpty(t, reason, f.Key)
		}
	}
	for _, k := range newBookFillFields {
		require.True(t, known[k], k)
	}
	for k := range newBookNotFilled {
		require.True(t, known[k], k)
	}
}
