// file: internal/plugins/metafetch/cover_backfill_test.go
// guid: 7d19e6d8-4799-4c75-a4ed-32c2d3c84c10

package metafetch

import (
	"context"
	"errors"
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

func coverEnv(s *database.PebbleStore, fa *fakeAudible, fc *fakeCovers, live bool) coverBackfillEnv {
	env := coverBackfillEnv{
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
		env.Writer = s
	}
	return env
}

func runCoverBackfill(t *testing.T, s *database.PebbleStore, fa *fakeAudible, fc *fakeCovers, live bool, p coverBackfillParams) coverBackfillResult {
	t.Helper()
	res, err := coverBackfillCore(context.Background(), p, coverEnv(s, fa, fc, live))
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

func TestCoverBackfill_LiveFillsOnlyTheConfirmedMissingCover(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	res := runCoverBackfill(t, s, fa, fc, true, coverBackfillParams{})

	require.EqualValues(t, 7, res.Scanned)
	require.EqualValues(t, 1, res.Filled)
	require.EqualValues(t, 1, res.SkippedHasCover)
	require.EqualValues(t, 1, res.SkippedNoASIN)
	require.EqualValues(t, 1, res.NotOnAudible, "Audible answered a different ASIN")
	require.EqualValues(t, 1, res.NoAudibleCover)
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

	again := runCoverBackfill(t, s, fa, fc, true, coverBackfillParams{})
	require.EqualValues(t, 0, again.Filled)
	require.EqualValues(t, 2, again.SkippedHasCover)
}

func TestCoverBackfill_PreviewDownloadsAndWritesNothing(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	res := runCoverBackfill(t, s, fa, fc, false, coverBackfillParams{})
	require.True(t, res.DryRun)
	require.EqualValues(t, 1, res.Filled)
	require.Len(t, res.Changes, 1)
	require.Equal(t, coverBackfillChange{BookID: ids["fill"], Title: "Glass Harbor", ASIN: "C001", AudibleTitle: "Glass Harbor", CoverURL: "https://img/C001.jpg"}, res.Changes[0])
	require.Len(t, res.Unconfirmed, 2)
	require.Empty(t, fc.saved)
	require.Empty(t, coverOf(t, s, ids["fill"]))
}

func TestCoverBackfill_LeavesStoredLockedTrashedAndRejectedAlone(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	only := coverBackfillParams{BookIDs: []string{ids["fill"]}}

	fc.stored[ids["fill"]] = true
	require.EqualValues(t, 1, runCoverBackfill(t, s, fa, fc, true, only).SkippedHasCover, "a cover file is on disk")
	delete(fc.stored, ids["fill"])

	require.NoError(t, metafetch.RecordRejection(s, ids["fill"], &metafetch.MetadataCandidate{Source: "Audible", Title: "Glass Harbor", ASIN: "C001"}))
	require.EqualValues(t, 1, runCoverBackfill(t, s, fa, fc, true, only).OwnerRejected)

	s, fa, fc, ids = coverFixture(t)
	only = coverBackfillParams{BookIDs: []string{ids["fill"]}}
	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: ids["fill"], Field: database.FieldKeyCoverURL, OverrideValue: new(`""`), OverrideLocked: true,
	}))
	require.EqualValues(t, 1, runCoverBackfill(t, s, fa, fc, true, only).SkippedLocked)
	require.Empty(t, fc.saved)
}

// A cover someone set while the image was downloading wins.
func TestCoverBackfill_CoverSetDuringTheDownloadIsKept(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.onSave = func() {
		_, err := s.ModifyBook(ids["fill"], func(b *database.Book) error { b.CoverURL = new("https://mine/new.jpg"); return nil })
		require.NoError(t, err)
	}
	res := runCoverBackfill(t, s, fa, fc, true, coverBackfillParams{BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 0, res.Filled)
	require.EqualValues(t, 1, res.ChangedMeanwhile)
	require.Equal(t, "https://mine/new.jpg", coverOf(t, s, ids["fill"]))
}

// One bad image is a counted per-book failure; an image host that is down
// stops the run instead of asking Audible about every remaining book.
func TestCoverBackfill_DownloadFailures(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.err = errors.New("status 503")
	res := runCoverBackfill(t, s, fa, fc, true, coverBackfillParams{})
	require.EqualValues(t, 1, res.Errored)
	require.Empty(t, coverOf(t, s, ids["fill"]))

	many := make([]string, coverBackfillMaxConsecutiveErrors+5)
	for i := range many {
		many[i] = ids["fill"]
	}
	_, err := coverBackfillCore(context.Background(), coverBackfillParams{BookIDs: many}, coverEnv(s, fa, fc, true))
	require.ErrorContains(t, err, "in a row")
}

func TestCoverBackfillKind_NeedsTheCoverStore(t *testing.T) {
	d := fakeKindDeps(t)
	d.Covers = nil
	_, _, err := runKind(t, byKind(t, (&Plugin{}).Kinds(d, nil), coverBackfillKind), tasks.ModePreview, nil, "")
	require.ErrorContains(t, err, "KindDeps.Covers is not set")
}

// Refusals a 2026-12-22 preview showed to be wrong: the book's own ASIN, and a
// record that says the same thing in another form.
func TestConfirmCover(t *testing.T) {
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
			ok, reason, detail := confirmCover(c.f, c.p)
			require.Equal(t, c.ok, ok, detail)
			require.Equal(t, c.reason, reason)
		})
	}
}
