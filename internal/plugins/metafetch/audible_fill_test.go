// file: internal/plugins/metafetch/audible_fill_test.go
// guid: 7d19e6d8-4799-4c75-a4ed-32c2d3c84c10

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// fakeCovers is the cover files on disk: stored by book id, and what a
// download answers. onSave runs during a download, for the races.
type fakeCovers struct {
	mu     sync.Mutex
	stored map[string]bool
	saved  []string
	err    error
	onSave func()
	// shows is the picture in a book's id-named file.
	shows map[string]string
}

func (f *fakeCovers) Has(id string) bool { return f.stored[id] }

func (f *fakeCovers) Save(_ context.Context, url string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.saved = append(f.saved, url)
	if f.onSave != nil {
		f.onSave()
	}
	return "/api/v1/covers/local/" + url[len("https://img/"):], nil
}

func (f *fakeCovers) Shows(_ context.Context, id, current, url string) (bool, error) {
	return f.shows[id] == url || current == "/api/v1/covers/local/"+url[len("https://img/"):], f.err
}

func (f *fakeCovers) Retire(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.stored, id)
	return nil
}

var coverOnly = []string{database.FieldKeyCoverURL}

func fillEnv(s *database.PebbleStore, fa *fakeAudible, fc *fakeCovers, live bool) audibleFillEnv {
	env := audibleFillEnv{
		kindEnv: kindEnv{
			Live:       live,
			Progress:   func(int, int, string) {},
			Items:      descSerialItems,
			Checkpoint: func(any) error { return nil },
		},
		Store:     s,
		NewClient: func() audibleIdentitySearcher { return fa },
		Covers:    fc,
	}
	if live {
		env.Writer = headASINBackfillWriter{store: s}
	}
	return env
}

func runAudibleFill(t *testing.T, s *database.PebbleStore, fa *fakeAudible, fc *fakeCovers, live bool, p audibleFillParams) audibleFillResult {
	t.Helper()
	res, err := audibleFillCore(context.Background(), p, fillEnv(s, fa, fc, live))
	require.NoError(t, err)
	return res
}

// coverFixture is one store with a book per case. Every book is by Jane Doe
// and ten hours long unless the case says otherwise.
func coverFixture(t *testing.T) (*database.PebbleStore, *fakeAudible, *fakeCovers, map[string]string) {
	t.Helper()
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	author := mkAuthor(t, s, "Jane Doe")
	ids := map[string]string{}
	add := func(name, title, asin string, runtimeSec int, prod *metadata.AudibleIdentity, edit func(*database.Book)) {
		b := &database.Book{Title: title, AuthorID: &author, FilePath: "/x/" + name + ".m4b", Duration: &runtimeSec}
		if asin != "" {
			b.ASIN = &asin
			fa.byASIN[asin] = prod
		}
		if edit != nil {
			edit(b)
		}
		ids[name] = mkBook(t, s, b).ID
	}
	prod := func(asin, title string) *metadata.AudibleIdentity {
		return &metadata.AudibleIdentity{ASIN: asin, Title: title, Authors: []string{"Jane Doe"}, RuntimeMin: 600, CoverURL: "https://img/" + asin + ".jpg"}
	}
	const tenHours = 36000
	add("fill", "Glass Harbor", "C001", tenHours, prod("C001", "Glass Harbor"), nil)
	add("covered", "Stone Orchard", "C002", tenHours, prod("C002", "Stone Orchard"), func(b *database.Book) { b.CoverURL = new("https://mine/c.jpg") })
	add("othertitle", "Paper Lanterns", "C003", tenHours, prod("C003", "A Different Book"), nil)
	add("piece", "Winter Road", "C004", 900, prod("C004", "Winter Road"), nil)
	add("replaced", "Salt Marsh", "C005", tenHours, prod("C999", "Salt Marsh"), nil)
	noImage := prod("C006", "Copper Field")
	noImage.CoverURL = ""
	add("noimage", "Copper Field", "C006", tenHours, noImage, nil)
	add("noasin", "Quiet Hills", "", tenHours, nil, nil)
	return s, fa, &fakeCovers{stored: map[string]bool{}}, ids
}

func coverOf(t *testing.T, s *database.PebbleStore, id string) string {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	if b.CoverURL == nil {
		return ""
	}
	return *b.CoverURL
}

func TestAudibleFill_LiveFillsOnlyTheConfirmedMissingCover(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{Fields: coverOnly})

	require.EqualValues(t, 7, res.Scanned)
	require.EqualValues(t, 1, res.Filled)
	require.EqualValues(t, 1, res.SkippedComplete)
	require.EqualValues(t, 1, res.SkippedNoASIN)
	require.EqualValues(t, 1, res.NotOnAudible, "Audible answered a different ASIN")
	require.EqualValues(t, 1, res.NothingToAdd)
	require.EqualValues(t, 2, res.NotConfirmed, "another title, and a 15 minute piece of a ten hour book")
	require.Equal(t, map[string]int64{rejectTitle: 1, rejectRuntimeConflict: 1}, res.NotConfirmedReasons)
	require.EqualValues(t, 5, res.Lookups, "no request for the covered or ASIN-less book")
	require.Equal(t, []string{"https://img/C001.jpg"}, fc.saved, "only the confirmed cover was downloaded")

	require.Equal(t, "/api/v1/covers/local/C001.jpg", coverOf(t, s, ids["fill"]))
	require.Equal(t, "https://mine/c.jpg", coverOf(t, s, ids["covered"]))
	for _, k := range []string{"othertitle", "piece", "replaced", "noimage", "noasin"} {
		require.Empty(t, coverOf(t, s, ids[k]), k)
	}
	hist, err := s.GetMetadataChangeHistory(ids["fill"], "cover_url", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hist, "the fill records a history row, so it can be undone")

	again := runAudibleFill(t, s, fa, fc, true, audibleFillParams{Fields: coverOnly})
	require.EqualValues(t, 0, again.Filled)
	require.EqualValues(t, 2, again.SkippedComplete)
}

func TestAudibleFill_PreviewDownloadsAndWritesNothing(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	res := runAudibleFill(t, s, fa, fc, false, audibleFillParams{Fields: coverOnly})
	require.True(t, res.DryRun)
	require.EqualValues(t, 1, res.Filled)
	require.Len(t, res.Changes, 1)
	require.Equal(t, audibleFillChange{BookID: ids["fill"], Title: "Glass Harbor", ASIN: "C001", AudibleTitle: "Glass Harbor", Fields: map[string]string{"cover_url": "https://img/C001.jpg"}}, res.Changes[0])
	require.Len(t, res.Unconfirmed, 2)
	require.Empty(t, fc.saved)
	require.Empty(t, coverOf(t, s, ids["fill"]))
}

func TestAudibleFill_LeavesStoredLockedTrashedAndRejectedAlone(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	only := audibleFillParams{Fields: coverOnly, BookIDs: []string{ids["fill"]}}

	fc.stored[ids["fill"]] = true
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, only).SkippedComplete, "a cover file is on disk")
	delete(fc.stored, ids["fill"])

	require.NoError(t, metafetch.RecordRejection(s, ids["fill"], &metafetch.MetadataCandidate{Source: "Audible", Title: "Glass Harbor", ASIN: "C001"}))
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, only).OwnerRejected)

	s, fa, fc, ids = coverFixture(t)
	only = audibleFillParams{Fields: coverOnly, BookIDs: []string{ids["fill"]}}
	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: ids["fill"], Field: database.FieldKeyCoverURL, OverrideValue: new(`""`), OverrideLocked: true,
	}))
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, only).SkippedLocked)
	require.Empty(t, fc.saved)
}

// A cover someone set while the image was downloading wins.
func TestAudibleFill_CoverSetDuringTheDownloadIsKept(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.onSave = func() {
		_, err := s.ModifyBook(ids["fill"], func(b *database.Book) error { b.CoverURL = new("https://mine/new.jpg"); return nil })
		require.NoError(t, err)
	}
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{Fields: coverOnly, BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 0, res.Filled)
	require.EqualValues(t, 1, res.ChangedMeanwhile)
	require.Equal(t, "https://mine/new.jpg", coverOf(t, s, ids["fill"]))
}

// One bad image is a counted per-book failure; an image host that is down
// stops the run instead of asking Audible about every remaining book.
func TestAudibleFill_DownloadFailures(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.err = errors.New("status 503")
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{Fields: coverOnly})
	require.EqualValues(t, 1, res.Errored)
	require.Empty(t, coverOf(t, s, ids["fill"]))

	many := make([]string, audibleFillMaxConsecutiveErrors+5)
	for i := range many {
		many[i] = ids["fill"]
	}
	_, err := audibleFillCore(context.Background(), audibleFillParams{Fields: coverOnly, BookIDs: many}, fillEnv(s, fa, fc, true))
	require.ErrorContains(t, err, "in a row")
}

func TestAudibleFillKind_NeedsTheCoverStore(t *testing.T) {
	d := fakeKindDeps(t)
	d.Covers = nil
	_, _, err := runKind(t, byKind(t, (&Plugin{}).Kinds(d, nil), audibleFillKind), tasks.ModePreview, nil, "")
	require.ErrorContains(t, err, "KindDeps.Covers is not set")
}

// Refusals a 2026-12-22 preview showed to be wrong: the book's own ASIN, and a
// record that says the same thing in another form.
func TestConfirmProduct(t *testing.T) {
	const min600 = 36000
	facts := func(title, raw string, sec int, authors ...string) asinBookFacts {
		return asinBookFacts{Title: title, RawTitle: raw, Authors: authors, RuntimeSec: sec}
	}
	prod := func(title, sub string, authors ...string) metadata.AudibleIdentity {
		return metadata.AudibleIdentity{ASIN: "C1", Title: title, Subtitle: sub, Authors: authors, RuntimeMin: 600}
	}
	for name, c := range map[string]struct {
		f      asinBookFacts
		p      metadata.AudibleIdentity
		ok     bool
		reason string
	}{
		"authors in one credit":              {facts("Glass Harbor", "", min600, "J. D. Roe, Seaworthy"), prod("Glass Harbor", "", "J.D. Roe", "Seaworthy"), true, ""},
		"another author still refuses":       {facts("Glass Harbor", "", min600, "Someone Else, Third"), prod("Glass Harbor", "", "J.D. Roe"), false, rejectAuthor},
		"same full title with a parenthesis": {facts("Tide by Tide: Sea Wars", "Tide by Tide: Sea Wars (The New Fleet)", min600, "Jane Doe"), prod("Tide by Tide: Sea Wars (The New Fleet)", "Book 9", "Jane Doe"), true, ""},
		"title holds Audible's subtitle":     {facts("Relics: (The Duchy)", "Relics: Shadow, Book 1 (The Duchy, Book 7)", min600, "Jane Doe"), prod("Relics", "Shadow, Book 1 (The Duchy, Book 7)", "Jane Doe"), true, ""},
		"audio stored twice":                 {facts("Glass Harbor", "", 2*min600+60, "Jane Doe"), prod("Glass Harbor", "", "Jane Doe"), true, ""},
		"half again as long":                 {facts("Glass Harbor", "", min600*3/2, "Jane Doe"), prod("Glass Harbor", "", "Jane Doe"), false, rejectRuntimeConflict},
		"a piece":                            {facts("Glass Harbor", "", min600/2, "Jane Doe"), prod("Glass Harbor", "", "Jane Doe"), false, rejectRuntimeConflict},
		"the same box set, same length":      {facts("Glass Harbor: Books 1-3", "", min600, "Jane Doe"), prod("Glass Harbor: Books 1-3", "", "Jane Doe"), true, ""},
		"the same box set, unknown length":   {facts("Glass Harbor: Books 1-3", "", 0, "Jane Doe"), prod("Glass Harbor: Books 1-3", "", "Jane Doe"), false, rejectBoxSet},
		"a box set for one book":             {facts("Glass Harbor", "", min600, "Jane Doe"), prod("Glass Harbor: Books 1-3", "", "Jane Doe"), false, rejectBoxSet},
	} {
		t.Run(name, func(t *testing.T) {
			ok, reason, detail := confirmProduct(c.f, c.p)
			require.Equal(t, c.ok, ok, detail)
			require.Equal(t, c.reason, reason)
		})
	}
}

// fullProduct is everything Audible can say about one book.
func fullProduct(asin, title string) *metadata.AudibleIdentity {
	return &metadata.AudibleIdentity{
		ASIN: asin, Title: title, Subtitle: "A Novel", Authors: []string{"Jane Doe"}, RuntimeMin: 600, FormatType: "unabridged",
		CoverURL: "https://img/" + asin + ".jpg", ISBN: "9781234567897", Description: "A long story.", Genres: []string{"Fantasy"},
		Narrators: []string{"Ann Reader", "Bob Voice"}, Publisher: "Harbor Audio", Language: "english", ReleaseYear: 2019,
		Explicit: new(true), Teaser: "Read it.",
		Series: []metadata.AudibleSeriesRef{{Title: "Other World", Sequence: "9"}, {Title: "Harbor Cycle", Sequence: "2.5"}},
	}
}

func blankOf(t *testing.T, s *database.PebbleStore, id string) *database.Book {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	return b
}

func TestAudibleFill_FillsEveryBlankFieldInOneLookup(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
	series, err := s.CreateSeries("Harbor Cycle", nil)
	require.NoError(t, err)
	_, err = s.ModifyBook(ids["fill"], func(b *database.Book) error {
		b.SeriesID = &series.ID
		b.Narrator = new("Unknown") // a placeholder is a blank
		return nil
	})
	require.NoError(t, err)
	only := []string{ids["fill"]}

	preview := runAudibleFill(t, s, fa, fc, false, audibleFillParams{BookIDs: only})
	require.EqualValues(t, 1, preview.Filled)
	require.Empty(t, fc.saved)
	require.Nil(t, blankOf(t, s, ids["fill"]).Publisher, "a preview writes nothing")

	before := fa.lookups.Load()
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: only})
	require.EqualValues(t, 1, fa.lookups.Load()-before)
	require.EqualValues(t, 1, res.Filled)
	require.Equal(t, preview.FilledFields, res.FilledFields, "the preview says what the live run does")
	require.Len(t, res.FilledFields, len(fillFields), "every field was blank and Audible had them all")
	require.EqualValues(t, 1, res.BlankFields["narrator"])

	b := blankOf(t, s, ids["fill"])
	require.Equal(t, "Ann Reader, Bob Voice", *b.Narrator)
	require.Equal(t, "Harbor Audio", *b.Publisher)
	require.NotEmpty(t, *b.Language)
	require.Equal(t, 2019, *b.AudiobookReleaseYear)
	require.Equal(t, "A long story.", *b.Description)
	require.Equal(t, "Fantasy", *b.Genre)
	require.Equal(t, "A Novel", *b.Subtitle)
	require.Equal(t, "9781234567897", *b.ISBN13)
	require.False(t, *b.Abridged)
	require.Equal(t, 600, *b.AudibleRuntimeMin)
	require.True(t, *b.Explicit)
	require.Equal(t, "2.5", *b.SeriesPositionRaw, "the number in the book's own series, not the product's first one")
	require.Nil(t, b.SeriesSequence, "2.5 is not a whole number")
	require.Equal(t, "/api/v1/covers/local/C001.jpg", *b.CoverURL)
	hist, err := s.GetMetadataChangeHistory(ids["fill"], "publisher", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hist)

	before = fa.lookups.Load()
	again := audibleFillParams{AfterBookID: ids["fill"][:len(ids["fill"])-1], Limit: 1}
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, again).SkippedComplete)
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: only, Fields: coverOnly}).SkippedComplete)
	require.LessOrEqual(t, fa.lookups.Load()-before, int64(1), "a full book costs no request")
}

func TestAudibleFill_NeverReplacesOrWritesALockedField(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
	_, err := s.ModifyBook(ids["fill"], func(b *database.Book) error {
		b.Publisher, b.AudiobookReleaseYear, b.ISBN10 = new("Mine"), new(2001), new("0123456789")
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: ids["fill"], Field: database.FieldKeyNarrator, OverrideValue: new(`""`), OverrideLocked: true,
	}))
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 1, res.Filled)
	b := blankOf(t, s, ids["fill"])
	require.Equal(t, "Mine", *b.Publisher)
	require.Equal(t, 2001, *b.AudiobookReleaseYear)
	require.Nil(t, b.ISBN13, "an ISBN-10 is an ISBN; the two could name different editions")
	require.Nil(t, b.Narrator)
	require.Nil(t, b.SeriesPositionRaw, "no series, so no number")
	require.Equal(t, "Fantasy", *b.Genre)
	require.EqualValues(t, 1, res.NoSeries)
}

// A bad image must not cost the book its other details.
func TestAudibleFill_ACoverThatFailsStillFillsTheRest(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
	fc.err = errors.New("status 503")
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 1, res.Errored)
	require.EqualValues(t, 1, res.Filled)
	require.Zero(t, res.FilledFields["cover_url"])
	require.Equal(t, "Harbor Audio", *blankOf(t, s, ids["fill"]).Publisher)
	require.Empty(t, coverOf(t, s, ids["fill"]))
}

func TestAudibleFill_ValuesThatAreNotOne(t *testing.T) {
	id := fullProduct("C001", "Glass Harbor")
	id.Narrators, id.Publisher, id.ReleaseYear = []string{"Unknown"}, "N/A", 2200
	id.Series = []metadata.AudibleSeriesRef{{Title: "Harbor Cycle", Sequence: "1-3"}}
	series := 4
	var keys []string
	for _, f := range planFill(&database.Book{SeriesID: &series}, "Harbor Cycle", database.FieldLocks{}, fillFields, id, "") {
		keys = append(keys, f.field.key)
	}
	for _, k := range []string{"narrator", "publisher", "audiobook_release_year", "series_position", "cover_url"} {
		require.NotContains(t, keys, k)
	}
	require.Contains(t, keys, "language")
}

func TestAudibleFill_UnknownFieldIsRefused(t *testing.T) {
	s, fa, fc, _ := coverFixture(t)
	_, err := audibleFillCore(context.Background(), audibleFillParams{Fields: []string{"title"}}, fillEnv(s, fa, fc, false))
	require.ErrorContains(t, err, `unknown field "title"`)
	require.Zero(t, fa.lookups.Load())
}

// The ASIN backfill gives a book it just identified the rest of Audible's
// details, and its preview counts them.
func TestASINBackfill_NewASINGetsItsDetails(t *testing.T) {
	for _, live := range []bool{false, true} {
		fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}, byTitle: map[string][]metadata.AudibleIdentity{}}
		_, s := newASINTestPlugin(t, fa)
		author := mkAuthor(t, s, "Jane Doe")
		sec := 36000
		id := mkBook(t, s, &database.Book{Title: "Glass Harbor", AuthorID: &author, FilePath: "/x/a.m4b", Duration: &sec}).ID
		p := fullProduct("C001", "Glass Harbor")
		p.Subtitle = ""
		p.Series = nil
		fa.byASIN["C001"], fa.byTitle["glass harbor"] = p, []metadata.AudibleIdentity{*p}
		fc := &fakeCovers{}
		env := asinBackfillEnv{kindEnv: fillEnv(s, fa, fc, live).kindEnv, Store: s, NewClient: func() audibleIdentitySearcher { return fa }, Covers: fc}
		if live {
			env.Writer = headASINBackfillWriter{store: s}
		}
		res, err := asinBackfillCore(context.Background(), asinBackfillParams{}, env)
		require.NoError(t, err)
		require.EqualValues(t, 1, res.MatchedWritten)
		require.EqualValues(t, 1, res.Details.Filled)
		require.EqualValues(t, 1, res.Details.FilledFields["narrator"])
		b := blankOf(t, s, id)
		if !live {
			require.Nil(t, b.ASIN)
			require.Nil(t, b.Narrator)
			require.Empty(t, fc.saved)
			continue
		}
		require.Equal(t, "C001", *b.ASIN)
		require.Equal(t, "Ann Reader, Bob Voice", *b.Narrator)
		require.Equal(t, 2019, *b.AudiobookReleaseYear)
		require.Equal(t, "/api/v1/covers/local/C001.jpg", *b.CoverURL)
	}
}

// A length up to 25% off still names the right book, but usually another
// recording of it: what belongs to the recording is then left blank.
func TestAudibleFill_RecordingFieldsNeedACloseLength(t *testing.T) {
	recording := []string{"narrator", "publisher", "audiobook_release_year", "isbn13", "abridged", "audible_runtime_min"}
	for name, c := range map[string]struct {
		sec  int
		same bool
	}{
		"4% longer":        {37440, true},
		"6% longer":        {38160, false},
		"24% shorter":      {27400, false},
		"unknown length":   {0, false},
		"audio held twice": {72000, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, fa, fc, ids := coverFixture(t)
			fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
			_, err := s.ModifyBook(ids["fill"], func(b *database.Book) error {
				b.Duration = nil
				if c.sec > 0 {
					b.Duration = &c.sec
				}
				return nil
			})
			require.NoError(t, err)
			res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{ids["fill"]}})
			require.EqualValues(t, 1, res.Filled)
			for _, k := range []string{"cover_url", "language", "description", "genre", "subtitle"} {
				require.EqualValues(t, 1, res.FilledFields[k], k)
			}
			for _, k := range recording {
				if c.same {
					require.EqualValues(t, 1, res.FilledFields[k], k)
					require.Zero(t, res.HeldFields[k], k)
				} else {
					require.Zero(t, res.FilledFields[k], k)
					require.EqualValues(t, 1, res.HeldFields[k], k)
				}
			}
			require.Equal(t, c.same, blankOf(t, s, ids["fill"]).Narrator != nil)
		})
	}
}

// Audible often uses the subtitle for the series and number, or repeats the
// title in it. That is not a subtitle worth storing.
func TestUsefulSubtitle(t *testing.T) {
	id := func(title, sub string) *metadata.AudibleIdentity {
		return &metadata.AudibleIdentity{Title: title, Subtitle: sub, Series: []metadata.AudibleSeriesRef{{Title: "Unbound Deathlord", Sequence: "3"}, {Title: "The New Frontiers Series", Sequence: "7"}}}
	}
	for _, c := range []struct{ book, title, sub, want string }{
		{"Corruption", "Corruption", "Unbound Deathlord, Book 3", ""},
		{"Terra", "Terra", "The New Frontiers Series, Book 7", ""},
		{"Terra", "Terra", "New Frontiers, Book Seven", ""},
		{"Corruption", "Corruption", "Book 3", ""},
		{"Terra: The Last Stand", "Terra", "The Last Stand", ""},
		{"Terra", "Terra", "Terra", ""},
		{"Terra", "Terra", "A Novel", "A Novel"},
		{"Terra", "Terra", "A LitRPG Adventure (Unbound Deathlord, Book 3)", "A LitRPG Adventure (Unbound Deathlord, Book 3)"},
		{"Terra", "Terra", "Unknown", ""},
	} {
		require.Equal(t, c.want, usefulSubtitle(&database.Book{Title: c.book}, id(c.title, c.sub)), c.sub)
	}
}

// Dead cover links are counted, do not read as an image host that is down,
// and the book's other fields are still filled.
func TestAudibleFill_DeadCoverLinksDoNotStopTheRun(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.err = fmt.Errorf("%w: status 404", metadata.ErrCoverNotFound)
	many := make([]string, audibleFillMaxConsecutiveErrors+5)
	for i := range many {
		many[i] = ids["fill"]
	}
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{Fields: coverOnly, BookIDs: many})
	require.EqualValues(t, len(many), res.CoverNotFound)
	require.Zero(t, res.Errored)

	fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
	res = runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 1, res.CoverNotFound)
	require.EqualValues(t, 1, res.Filled)
}

func TestAudibleFill_ReplaceCover(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	const stored = "/api/v1/covers/local/"
	_, err := audibleFillCore(context.Background(), audibleFillParams{Fields: coverOnly, ReplaceCover: true}, fillEnv(s, fa, fc, true))
	require.ErrorContains(t, err, "book_ids", "never the whole library")

	fc.stored[ids["covered"]] = true
	p := audibleFillParams{Fields: coverOnly, BookIDs: []string{ids["covered"], ids["othertitle"], ids["noimage"]}, ReplaceCover: true}
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, false, p).Filled)
	require.Equal(t, "https://mine/c.jpg", coverOf(t, s, ids["covered"]))
	require.True(t, fc.stored[ids["covered"]])

	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, p).Filled)
	require.Equal(t, stored+"C002.jpg", coverOf(t, s, ids["covered"]))
	require.False(t, fc.stored[ids["covered"]], "an id-named file would still be shown")
	require.Empty(t, coverOf(t, s, ids["othertitle"]), "the product must be the book")
	hist, err := s.GetMetadataChangeHistory(ids["covered"], database.FieldKeyCoverURL, 5)
	require.NoError(t, err)
	require.Len(t, hist, 1)

	require.Zero(t, runAudibleFill(t, s, fa, fc, true, p).Filled, "it has this cover already")

	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: ids["fill"], Field: database.FieldKeyCoverURL, OverrideValue: new("\"x\""), OverrideLocked: true}))
	p.BookIDs = []string{ids["fill"]}
	require.Zero(t, runAudibleFill(t, s, fa, fc, true, p).Filled, "locked")
}

func TestDiskCovers_ShowsAndRetire(t *testing.T) {
	root := t.TempDir()
	d := diskCovers{root: func() string { return root }}
	own := filepath.Join(root, "covers", "B1.jpg")
	require.NoError(t, os.MkdirAll(filepath.Dir(own), 0o755))
	require.NoError(t, os.WriteFile(own, []byte("old"), 0o644))
	require.True(t, d.Has("B1"))
	require.NoError(t, d.Retire("B1"))
	require.False(t, d.Has("B1"))
	kept, err := os.ReadFile(own + ".replaced")
	require.NoError(t, err)
	require.Equal(t, "old", string(kept))
	require.NoError(t, d.Retire("B1"), "nothing to put aside")
}
