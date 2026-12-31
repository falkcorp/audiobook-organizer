// file: internal/plugins/metafetch/audible_fill_edition_test.go
// guid: 72c5b9a5-a43f-4e2b-8fd3-1e954eb2e552

package metafetch

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

func TestAudibleFill_RightEdition(t *testing.T) {
	const old, right = "UK01", "US01"
	edition := func(asin, narrator string, minutes int) *metadata.AudibleIdentity {
		p := fullProduct(asin, "Glass Harbor")
		p.Narrators, p.RuntimeMin = []string{narrator}, minutes
		return p
	}
	for _, tc := range []struct {
		name string
		// narrator is the book's; it runs 600 minutes.
		narrator string
		us       []*metadata.AudibleIdentity
		foreign  *metadata.AudibleIdentity
		setup    func(t *testing.T, s *database.PebbleStore, id string)
		want     string // the ASIN afterwards
		reason   string
		doubt    bool
		blank    bool // the narrator and description stay blank
	}{
		{name: "another country's number of the same recording", us: []*metadata.AudibleIdentity{edition(right, "Ann Reader", 600), edition("US02", "Bob Voice", 600)},
			foreign: edition(old, "Ann Reader", 600), want: right, reason: editionNotInStore},
		{name: "another country's recording that the US does not sell", us: []*metadata.AudibleIdentity{edition("US02", "Bob Voice", 600)},
			foreign: edition(old, "Ann Reader", 600), want: old, reason: editionNotInStore, doubt: true},
		{name: "another recording, narrator and length prove the right one", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 602)}, want: right, reason: editionOtherLength},
		{name: "same length, another narrator", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 600), edition(right, "Ann Reader", 600)}, want: right, reason: editionOtherNarrator},
		{name: "no narrator to prove it by",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 600)}, want: old, reason: editionOtherLength, doubt: true, blank: true},
		{name: "the right narrator at another length", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 610)}, want: old, reason: editionOtherLength, doubt: true, blank: true},
		{name: "two editions fit", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 600), edition("US02", "Ann Reader", 601)}, want: old, reason: editionOtherLength, doubt: true, blank: true},
		{name: "the author as narrator says nothing", narrator: "Jane Doe", us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 600)}, want: old},
		{name: "the ASIN fits", narrator: "Ann Reader", us: []*metadata.AudibleIdentity{edition(old, "Ann Reader", 600), edition(right, "Ann Reader", 600)}, want: old},
		{name: "a locked ASIN", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 600)}, want: old, blank: true,
			setup: func(t *testing.T, s *database.PebbleStore, id string) {
				require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: id, Field: database.FieldKeyASIN, OverrideValue: new("\"UK01\""), OverrideLocked: true}))
			}},
		{name: "a record a person rejected", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Ann Reader", 600)}, want: old, reason: editionRejected, doubt: true, blank: true,
			setup: func(t *testing.T, s *database.PebbleStore, id string) {
				require.NoError(t, metafetch.RecordRejection(s, id, &metafetch.MetadataCandidate{Source: "Audible", Title: "Another Harbor", ASIN: old}))
			}},
		{name: "another book has the right one", narrator: "Ann Reader",
			us: []*metadata.AudibleIdentity{edition(old, "Bob Voice", 420), edition(right, "Ann Reader", 600)}, want: old, reason: editionOtherLength, doubt: true, blank: true,
			setup: func(t *testing.T, s *database.PebbleStore, _ string) {
				mkBook(t, s, &database.Book{Title: "Glass Harbor", ASIN: new(right), FilePath: "/x/twin.m4b"})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}, byTitle: map[string][]metadata.AudibleIdentity{}, elsewhere: map[string]*metadata.AudibleIdentity{}}
			_, s := newASINTestPlugin(t, fa)
			author := mkAuthor(t, s, "Jane Doe")
			b := &database.Book{Title: "Glass Harbor", AuthorID: &author, FilePath: "/x/a.m4b", Duration: new(36000), ASIN: new(old)}
			if tc.narrator != "" {
				b.Narrator = &tc.narrator
			}
			id := mkBook(t, s, b).ID
			for _, p := range tc.us {
				fa.byASIN[p.ASIN] = p
				short := *p
				short.Narrators = nil // as an answer from the shared cache may be
				fa.byTitle["glass harbor"] = append(fa.byTitle["glass harbor"], short)
			}
			if tc.foreign != nil {
				fa.elsewhere[old] = tc.foreign
			}
			if tc.setup != nil {
				tc.setup(t, s, id)
			}
			fc := &fakeCovers{}
			preview := runAudibleFill(t, s, fa, fc, false, audibleFillParams{BookIDs: []string{id}})
			require.Equal(t, old, *blankOf(t, s, id).ASIN)
			live := runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{id}})
			require.Equal(t, preview.Editions, live.Editions)
			require.Equal(t, preview.FilledFields, live.FilledFields)

			got := blankOf(t, s, id)
			require.Equal(t, tc.want, *got.ASIN)
			require.Equal(t, tc.doubt, live.ASINsInDoubt == 1)
			require.Equal(t, tc.want != old, live.ASINsCorrected == 1)
			if tc.reason == "" {
				require.Empty(t, live.Editions)
			} else {
				require.Len(t, live.Editions, 1)
				require.Equal(t, tc.reason, live.Editions[0].Reason)
			}
			if tc.blank {
				require.Nil(t, got.Publisher, "nothing from another recording")
			}
			if tc.want == right {
				require.Equal(t, "Ann Reader", *got.Narrator)
				require.NotNil(t, got.Description)
			}
			before := fa.lookups.Load() + fa.calls.Load()
			runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
			if tc.setup == nil {
				require.Equal(t, before, fa.lookups.Load()+fa.calls.Load(), "a decided book is not asked about again")
			}
		})
	}
}

// What the wrong record had put on the book goes with its ASIN; what came from
// elsewhere stays.
func TestAudibleFill_RightEditionReplacesTheWrongRecordsValues(t *testing.T) {
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}, byTitle: map[string][]metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	author := mkAuthor(t, s, "Jane Doe")
	wrong, right := fullProduct("US00", "Glass Harbor"), fullProduct("US01", "Glass Harbor")
	wrong.Narrators, wrong.RuntimeMin, wrong.ReleaseYear, wrong.ISBN = []string{"Bob Voice"}, 420, 1999, "9780306406157"
	fa.byASIN["US00"], fa.byASIN["US01"] = wrong, right
	fa.byTitle["glass harbor"] = []metadata.AudibleIdentity{*wrong, *right}
	id := mkBook(t, s, &database.Book{Title: "Glass Harbor", AuthorID: &author, FilePath: "/x/a.m4b", Duration: new(36000), ASIN: new("US00"),
		Narrator: new("Ann Reader"), AudiobookReleaseYear: new(1999), ISBN13: new("9780306406157"), Publisher: new("My Press")}).ID
	res := runAudibleFill(t, s, fa, &fakeCovers{}, true, audibleFillParams{})
	require.EqualValues(t, 1, res.ASINsCorrected)
	b := blankOf(t, s, id)
	require.Equal(t, 2019, *b.AudiobookReleaseYear)
	require.Equal(t, "9781234567897", *b.ISBN13)
	require.Equal(t, "My Press", *b.Publisher)
	hist, err := s.GetMetadataChangeHistory(id, "asin", 1)
	require.NoError(t, err)
	require.Len(t, hist, 1, "the correction can be undone")

	// Undone, it is not made again.
	_, err = s.ModifyBook(id, func(b *database.Book) error { b.ASIN = new("US00"); return nil })
	require.NoError(t, err)
	undo := *hist[0].PreviousValue
	require.NoError(t, s.RecordMetadataChange(&database.MetadataChangeRecord{BookID: id, Field: "asin", NewValue: &undo, ChangeType: "undo", ChangedAt: hist[0].ChangedAt.Add(1e9)}))
	require.Zero(t, runAudibleFill(t, s, fa, &fakeCovers{}, true, audibleFillParams{}).ASINsCorrected)
	require.Equal(t, "US00", *blankOf(t, s, id).ASIN)
}

// The wrong record is often another volume of the series: its description and
// subtitle go with its ASIN, a text from elsewhere and a locked one stay.
func TestAudibleFill_RightEditionReplacesTheWrongVolumesText(t *testing.T) {
	const wrongText = "The <b>third</b> harbor &amp; its end."
	for _, tc := range []struct {
		name, had, want string
		lock            bool
	}{
		{name: "the wrong volume's", had: "The third harbor & its  end.", want: "The first harbor."},
		{name: "the wrong volume's teaser", had: "Volume three!", want: "The first harbor."},
		{name: "someone's own", had: "My own words.", want: "My own words."},
		{name: "locked", had: wrongText, want: wrongText, lock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}, byTitle: map[string][]metadata.AudibleIdentity{}}
			_, s := newASINTestPlugin(t, fa)
			author := mkAuthor(t, s, "Jane Doe")
			wrong, right := fullProduct("US03", "Glass Harbor"), fullProduct("US01", "Glass Harbor")
			wrong.RuntimeMin, wrong.Description, wrong.Teaser, wrong.Subtitle = 420, wrongText, "Volume three!", "The Last Tide"
			right.Description, right.Subtitle = "The first harbor.", "The First Tide"
			fa.byASIN["US03"], fa.byASIN["US01"] = wrong, right
			fa.byTitle["glass harbor"] = []metadata.AudibleIdentity{*wrong, *right}
			id := mkBook(t, s, &database.Book{Title: "Glass Harbor", AuthorID: &author, FilePath: "/x/a.m4b", Duration: new(36000), ASIN: new("US03"),
				Narrator: new("Ann Reader"), Description: new(tc.had), Subtitle: new("The Last Tide")}).ID
			if tc.lock {
				require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: id, Field: database.FieldKeyDescription, OverrideValue: new("\"x\""), OverrideLocked: true}))
			}
			res := runAudibleFill(t, s, fa, &fakeCovers{}, true, audibleFillParams{})
			require.EqualValues(t, 1, res.ASINsCorrected)
			b := blankOf(t, s, id)
			require.Equal(t, tc.want, *b.Description)
			require.Equal(t, "The First Tide", *b.Subtitle)
			hist, err := s.GetMetadataChangeHistory(id, "description", 5)
			require.NoError(t, err)
			require.Equal(t, tc.had != tc.want, len(hist) == 1, "a replaced text can be undone")
		})
	}
}

// A cover that is the wrong volume's picture is replaced, another one stays.
func TestAudibleFill_RightEditionReplacesTheWrongVolumesCover(t *testing.T) {
	const local = "/api/v1/covers/local/"
	for _, tc := range []struct {
		name, had, want string
		file            string // the picture in the book's id-named file
		lock            bool
	}{
		{name: "the wrong volume's", had: local + "US03.jpg", want: local + "US01.jpg"},
		{name: "the wrong volume's, in a file of the book", had: local + "id.jpg", file: "https://img/US03.jpg", want: local + "US01.jpg"},
		{name: "another picture", had: local + "mine.jpg", want: local + "mine.jpg"},
		{name: "locked", had: local + "US03.jpg", want: local + "US03.jpg", lock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}, byTitle: map[string][]metadata.AudibleIdentity{}}
			_, s := newASINTestPlugin(t, fa)
			author := mkAuthor(t, s, "Jane Doe")
			wrong, right := fullProduct("US03", "Glass Harbor"), fullProduct("US01", "Glass Harbor")
			wrong.RuntimeMin = 420
			fa.byASIN["US03"], fa.byASIN["US01"] = wrong, right
			fa.byTitle["glass harbor"] = []metadata.AudibleIdentity{*wrong, *right}
			id := mkBook(t, s, &database.Book{Title: "Glass Harbor", AuthorID: &author, FilePath: "/x/a.m4b", Duration: new(36000), ASIN: new("US03"),
				Narrator: new("Ann Reader"), CoverURL: new(tc.had)}).ID
			fc := &fakeCovers{stored: map[string]bool{}, shows: map[string]string{}}
			if tc.file != "" {
				fc.stored[id], fc.shows[id] = true, tc.file
			}
			if tc.lock {
				require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: id, Field: database.FieldKeyCoverURL, OverrideValue: new("\"x\""), OverrideLocked: true}))
			}
			preview := runAudibleFill(t, s, fa, fc, false, audibleFillParams{})
			require.Equal(t, tc.had, coverOf(t, s, id))
			live := runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
			require.EqualValues(t, 1, live.ASINsCorrected)
			require.Equal(t, preview.FilledFields, live.FilledFields)
			require.Equal(t, tc.want, coverOf(t, s, id))
			require.False(t, fc.stored[id])
		})
	}
}
