// file: internal/plugins/maintenance/missing_series_fixer_test.go
// guid: 3a330247-fb4f-4595-951f-f504bada3d33

package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

// msLibrary is a library whose books point at series rows that are gone.
type msLibrary struct {
	t      *testing.T
	st     *database.PebbleStore
	dir    string
	author int
	// dead, dead2 and dead3 are ids of deleted series.
	dead, dead2, dead3 int
}

type msBook struct {
	title, folder, group string
	series, number       int
	hidden, trashed      bool
	// tags are the series and its part in the file's tags.
	tagSeries, tagPart string
}

func newMSLibrary(t *testing.T) *msLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := &msLibrary{t: t, st: st, dir: t.TempDir()}
	a, err := st.CreateAuthor("Rowan Pell")
	require.NoError(t, err)
	l.author = a.ID
	l.series("Kept Apart")
	for _, id := range []*int{&l.dead, &l.dead2, &l.dead3} {
		*id = l.series("Gone")
		require.NoError(t, st.DeleteSeries(*id))
	}
	return l
}

func (l *msLibrary) series(name string) int {
	l.t.Helper()
	s, err := l.st.CreateSeries(name, &l.author)
	require.NoError(l.t, err)
	return s.ID
}

func (l *msLibrary) book(b msBook) string {
	l.t.Helper()
	dir := filepath.Join(l.dir, "Rowan Pell", b.title)
	if b.folder != "" {
		dir = filepath.Join(l.dir, b.folder)
	}
	require.NoError(l.t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, b.title+strconv.FormatBool(b.hidden)+".mp3")
	require.NoError(l.t, os.WriteFile(path, msTaggedFile(b), 0o644))
	primary := !b.hidden
	row := &database.Book{Title: b.title, AuthorID: &l.author, FilePath: path, Format: "mp3", IsPrimaryVersion: &primary}
	if b.number != 0 {
		row.SeriesSequence = &b.number
	}
	if b.group != "" {
		row.VersionGroupID = &b.group
	}
	if b.trashed {
		row.MarkedForDeletion = &b.trashed
	}
	got, err := l.st.CreateBook(row)
	require.NoError(l.t, err)
	if b.series != 0 {
		// A dead link is a row an older build left: a book write refuses one now.
		_, err = l.st.SeedLegacyBookRowForTest(got.ID, func(r *database.Book) error { r.SeriesID = &b.series; return nil })
		require.NoError(l.t, err)
	}
	require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: got.ID, FilePath: path, Format: "mp3"}))
	return got.ID
}

// msTaggedFile is an ID3v2.3 tag with the book's title and series.
func msTaggedFile(b msBook) []byte {
	frame := func(id, text string) []byte {
		n := len(text) + 1
		return append([]byte{id[0], id[1], id[2], id[3], byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 0, 0, 0}, text...)
	}
	body := frame("TIT2", b.title)
	if b.tagSeries != "" {
		body = append(body, frame("TXXX", "SERIES\x00"+b.tagSeries)...)
	}
	if b.tagPart != "" {
		body = append(body, frame("TXXX", "SERIES_INDEX\x00"+b.tagPart)...)
	}
	n := len(body)
	head := []byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 127), byte(n >> 14 & 127), byte(n >> 7 & 127), byte(n & 127)}
	return append(append(head, body...), make([]byte, 2048)...)
}

// was records that book moved out of (or into) series id when it had a name.
func (l *msLibrary) was(book string, id int, value string) {
	l.t.Helper()
	v, none := strconv.Quote(value), `""`
	require.NoError(l.t, l.st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: book, Field: database.HistoryFieldSeries,
		PreviousValue: &none, NewValue: &v, ChangeType: "fetched", ChangedAt: time.Now(),
		PreviousRef: &database.MetadataChangeRef{}, NewRef: &database.MetadataChangeRef{SeriesID: &id}}))
}

func (l *msLibrary) fixer() *missingSeriesFixer {
	return newMissingSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}})
}

func (l *msLibrary) plan() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), l.fixer(), nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	rows := map[string]repairs.Row{}
	for _, r := range res.Rows {
		rows[r.RowID] = r
	}
	return res, rows
}

func (l *msLibrary) apply(res *repairs.PlanResult, ids ...string) *repairs.ApplyResult {
	l.t.Helper()
	w := repairs.NewWriter(l.st, l.st, missingSeriesFixerID, "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-ms")
	out, err := repairrun.Apply(context.Background(), l.fixer(), res, "plan-ms", ids, repairrun.Deps{Guard: l.st, Writer: w, OpID: "op-ms"})
	require.NoError(l.t, err)
	return out
}

// in is the name of the book's series and its number, "" and 0 without one.
func (l *msLibrary) in(book string) (string, int) {
	l.t.Helper()
	b, err := l.st.GetBookByID(book)
	require.NoError(l.t, err)
	n := 0
	if b.SeriesSequence != nil {
		n = *b.SeriesSequence
	}
	if b.SeriesID == nil {
		return "", n
	}
	s, err := l.st.GetSeriesByID(*b.SeriesID)
	require.NoError(l.t, err)
	require.NotNil(l.t, s, "book %s still points at a series that does not exist", book)
	return s.Name, n
}

// Each source gives the name in turn, and applying the rows leaves no book with
// a dead link.
func TestMissingSeriesFixer_Sources(t *testing.T) {
	l := newMSLibrary(t)
	// The history names the series: every book with the id gets it.
	first := l.book(msBook{title: "Night Falls", series: l.dead, number: 1})
	second := l.book(msBook{title: "Day Breaks", series: l.dead, number: 2, tagSeries: "Something Else"})
	trashed := l.book(msBook{title: "Old Copy", series: l.dead, trashed: true})
	l.was(trashed, l.dead, "Lanterns")
	l.was(first, l.dead, "#"+strconv.Itoa(l.dead))
	// Another version of the book is in a series.
	live := l.series("Harbour")
	l.book(msBook{title: "Low Tide", series: live, number: 4, group: "g1"})
	hidden := l.book(msBook{title: "Low Tide", series: l.dead2, group: "g1", hidden: true})
	// A version group with another book in it says nothing.
	mixed := l.book(msBook{title: "High Tide", series: l.dead2, group: "g1", hidden: true, tagSeries: "Moorings", tagPart: "7"})
	folder := l.book(msBook{title: "Ember", folder: "Rowan Pell/Kindling/03 - Ember", series: l.dead3})
	nothing := l.book(msBook{title: "Alone", series: l.dead3, number: 9})
	fine := l.book(msBook{title: "Fine", series: live, number: 5})

	res, rows := l.plan()
	require.Len(t, rows, 6, "books in the trash and in a real series are no rows")
	for id, want := range map[string]struct {
		class, series, number string
		risk                  string
	}{
		first:  {msFromHistory, "Lanterns", "1", repairs.RiskLow},
		second: {msFromHistory, "Lanterns", "2", repairs.RiskLow},
		// One deleted series, two names: both need a look.
		hidden:  {msFromVersion, "Harbour", "4", repairs.RiskReview},
		mixed:   {msFromTags, "Moorings", "7", repairs.RiskReview},
		folder:  {msFromFolder, "Kindling", "3", repairs.RiskReview},
		nothing: {msNothing, "", "", repairs.RiskReview},
	} {
		r := rows[id]
		assert.True(t, r.Applicable(), "%+v", r)
		assert.Equal(t, want.class, r.Class, r.Title)
		assert.Equal(t, want.series, r.Proposed["series"], r.Title)
		assert.Equal(t, want.number, r.Proposed["series_sequence"], r.Title)
		assert.Equal(t, want.risk, r.Risk, "%s: %s", r.Title, r.Reason)
	}

	out := l.apply(res, first, second, hidden, mixed, folder, nothing)
	require.Equal(t, 6, out.Applied, "%+v", out)
	for id, want := range map[string]struct {
		series string
		number int
	}{first: {"Lanterns", 1}, second: {"Lanterns", 2}, hidden: {"Harbour", 4}, mixed: {"Moorings", 7},
		folder: {"Kindling", 3}, nothing: {"", 0}, fine: {"Harbour", 5}} {
		series, number := l.in(id)
		assert.Equal(t, want.series, series)
		assert.Equal(t, want.number, number)
	}
	_, rows = l.plan()
	require.Empty(t, rows, "a second run has nothing left")
}

// A stored number another source contradicts, and sources that disagree, need
// a look; the stored number stays.
func TestMissingSeriesFixer_Doubts(t *testing.T) {
	l := newMSLibrary(t)
	number := l.book(msBook{title: "Night Falls", series: l.dead, number: 3, tagSeries: "Lanterns", tagPart: "5"})
	names := l.book(msBook{title: "Ember", folder: "Rowan Pell/Kindling/03 - Ember", series: l.dead2, tagSeries: "Lanterns"})
	same := l.book(msBook{title: "Ash", folder: "Rowan Pell/The Kindling/04 - Ash", series: l.dead3, tagSeries: "Kindling Series"})

	_, rows := l.plan()
	assert.Equal(t, repairs.RiskReview, rows[number].Risk)
	assert.Equal(t, "3", rows[number].Proposed["series_sequence"])
	assert.Equal(t, repairs.RiskReview, rows[names].Risk)
	assert.Contains(t, rows[names].Reason, "Kindling")
	assert.True(t, msNoOtherDoubt(rows[same]), rows[same].Reason)
	assert.Equal(t, "4", rows[same].Proposed["series_sequence"])
}

// A name that is no series is not proposed.
func TestMissingSeriesFixer_NoSeriesNames(t *testing.T) {
	l := newMSLibrary(t)
	for _, name := range []string{"Rowan Pell", "read by Ann Writer"} {
		id := l.book(msBook{title: "Night Falls", series: l.dead, tagSeries: name, hidden: name == "Rowan Pell"})
		_, rows := l.plan()
		assert.Equal(t, msNothing, rows[id].Class, name)
	}
}

// Locked books are held, and a row whose book changed after the plan is not
// written.
func TestMissingSeriesFixer_LockedAndChanged(t *testing.T) {
	l := newMSLibrary(t)
	locked := l.book(msBook{title: "Kept", series: l.dead, tagSeries: "Lanterns"})
	require.NoError(t, l.st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked,
		Field: database.FieldKeySeriesName, OverrideLocked: true, UpdatedAt: time.Now()}))
	moved := l.book(msBook{title: "Moved", series: l.dead, tagSeries: "Lanterns"})
	numbered := l.book(msBook{title: "Numbered", series: l.dead, tagSeries: "Lanterns"})

	res, rows := l.plan()
	require.Equal(t, junkSkipUserLocked, rows[locked].Skipped)
	live, six := l.series("Harbour"), 6
	_, err := l.st.ModifyBook(moved, func(b *database.Book) error { b.SeriesID = &live; return nil })
	require.NoError(t, err)
	_, err = l.st.ModifyBook(numbered, func(b *database.Book) error { b.SeriesSequence = &six; return nil })
	require.NoError(t, err)

	out := l.apply(res, locked, moved, numbered)
	require.Zero(t, out.Applied, "%+v", out)
	series, _ := l.in(moved)
	require.Equal(t, "Harbour", series)
	b, err := l.st.GetBookByID(numbered)
	require.NoError(t, err)
	require.Equal(t, l.dead, *b.SeriesID)
}

// The names of the first preview of a real library that were no series, or not
// one to take without a look (made-up books, same shapes).
func TestMissingSeriesFixer_NameShapes(t *testing.T) {
	// The name itself raises no doubt.
	const onlyTags = "only tags"
	for name, tc := range map[string]struct {
		title, tags, part string
		number            int
		want, seq, risk   string
	}{
		"article":           {title: "Low Tide", tags: "The"},
		"number":            {title: "Low Tide", tags: "002"},
		"track":             {title: "Low Tide", tags: "- 02/16"},
		"unknown album":     {title: "Low Tide", tags: "Unknown album (03/03/2015 10:11:12)"},
		"edition":           {title: "Low Tide", tags: "Harbour Lights (Unabridged)", part: "2", want: "Harbour Lights", seq: "2", risk: onlyTags},
		"year":              {title: "Low Tide", tags: "1632", part: "2", want: "1632", seq: "2", risk: repairs.RiskReview},
		"own title":         {title: "Low Tide", tags: "Low Tide", want: "Low Tide", risk: repairs.RiskReview},
		"own title, first":  {title: "Low Tide", tags: "Low Tide", number: 1, want: "Low Tide", seq: "1", risk: repairs.RiskReview},
		"title and series":  {title: "Low Tide", tags: "Low Tide: Harbour", number: 2, want: "Harbour", seq: "2", risk: repairs.RiskReview},
		"title with The":    {title: "The Low Tide", tags: "Low Tide", number: 2, want: "Low Tide", seq: "2", risk: repairs.RiskReview},
		"series and title":  {title: "Low Tide", tags: "Harbour - Low Tide", number: 2, want: "Harbour", seq: "2", risk: repairs.RiskReview},
		"title inside":      {title: "Low Tide", tags: "Harbour Low Tide Omnia", number: 2, want: "Harbour Low Tide Omnia", seq: "2", risk: repairs.RiskReview},
		"place alone":       {title: "Low Tide", tags: "Book 06"},
		"brackets":          {title: "Low Tide", tags: "Harbour [01] The Pier [02]", number: 2, want: "Harbour [01] The Pier [02]", seq: "2", risk: repairs.RiskReview},
		"episode":           {title: "Low Tide", tags: "Harbour Wars Episode I", number: 1, want: "Harbour Wars Episode I", seq: "1", risk: repairs.RiskReview},
		"genre":             {title: "Low Tide", tags: "romance", number: 8, want: "romance", seq: "8", risk: repairs.RiskReview},
		"part of a book":    {title: "Low Tide", tags: "Harbour: Year Two 2 of 3", want: "Harbour: Year Two 2 of 3", risk: repairs.RiskReview},
		"cut title":         {title: "Low Tide", tags: "Harbour: A Tale (Harbour", want: "Harbour: A Tale (Harbour", risk: repairs.RiskReview},
		"title's number":    {title: "Harbour 12", tags: "Harbour", part: "4", want: "Harbour", seq: "4", risk: repairs.RiskReview},
		"a word like pack":  {title: "Low Tide", tags: "Wolf Pack", number: 3, want: "Wolf Pack", seq: "3", risk: repairs.RiskReview},
		"kind of recording": {title: "Low Tide", tags: "Radio Drama", number: 3, want: "Radio Drama", seq: "3", risk: repairs.RiskReview},
		"author's name":     {title: "Low Tide", tags: "Rowan Pell (Harbour)", number: 3, want: "Rowan Pell (Harbour)", seq: "3", risk: repairs.RiskReview},
		"twice":             {title: "Low Tide", tags: "Wild Pier Wild Pier Saga", number: 3, want: "Wild Pier Wild Pier Saga", seq: "3", risk: repairs.RiskReview},
		"half, none stored": {title: "Low Tide (Harbour 2.5)", tags: "Harbour", part: "2", want: "Harbour", risk: repairs.RiskReview},
		"half, whole kept":  {title: "Low Tide (Harbour 2.5)", tags: "Harbour", number: 2, want: "Harbour", seq: "2", risk: repairs.RiskReview},
		"a whole with .0":   {title: "Low Tide 2.0", tags: "Harbour", number: 2, want: "Harbour", seq: "2", risk: onlyTags},
		"the name is plain": {title: "Low Tide", tags: "The Harbour", number: 3, want: "The Harbour", seq: "3", risk: onlyTags},
	} {
		t.Run(name, func(t *testing.T) {
			l := newMSLibrary(t)
			id := l.book(msBook{title: tc.title, series: l.dead, number: tc.number, tagSeries: tc.tags, tagPart: tc.part})
			_, rows := l.plan()
			r := rows[id]
			if tc.want == "" {
				assert.Equal(t, msNothing, r.Class, "%+v", r.Evidence)
				return
			}
			assert.Equal(t, tc.want, r.Proposed["series"], "%+v", r.Evidence)
			assert.Equal(t, tc.seq, r.Proposed["series_sequence"])
			assert.Equal(t, repairs.RiskReview, r.Risk, "no name that only tags give is low risk")
			assert.Equal(t, tc.risk == onlyTags, msNoOtherDoubt(r), r.Reason)
		})
	}
}

// A version in a series that is no series is no source, and one whose series
// carries an edition gives the name without it.
func TestMissingSeriesFixer_VersionInABadSeries(t *testing.T) {
	l := newMSLibrary(t)
	junk, edition := l.series("The"), l.series("Harbour (Abridged)")
	l.book(msBook{title: "Low Tide", series: junk, group: "g1"})
	a := l.book(msBook{title: "Low Tide", series: l.dead, group: "g1", hidden: true})
	l.book(msBook{title: "High Tide", series: edition, number: 2, group: "g2"})
	b := l.book(msBook{title: "High Tide", series: l.dead2, group: "g2", hidden: true})
	res, rows := l.plan()
	assert.Equal(t, msNothing, rows[a].Class)
	assert.Equal(t, "Harbour", rows[b].Proposed["series"])
	require.Equal(t, 1, l.apply(res, b).Applied)
	name, number := l.in(b)
	assert.Equal(t, "Harbour", name)
	assert.Equal(t, 2, number)
}

// Two sources of one series that give different numbers need a look, also when
// the book has none.
func TestMissingSeriesFixer_SourcesDisagreeOnTheNumber(t *testing.T) {
	l := newMSLibrary(t)
	id := l.book(msBook{title: "Ember", folder: "Rowan Pell/Kindling/03 - Ember", series: l.dead, tagSeries: "Kindling", tagPart: "4"})
	_, rows := l.plan()
	assert.Equal(t, repairs.RiskReview, rows[id].Risk, rows[id].Reason)
	assert.Equal(t, "4", rows[id].Proposed["series_sequence"])
	assert.Contains(t, rows[id].Reason, "folder says 3")
}

// The books of one deleted series were in one series: names that differ need a
// look.
func TestMissingSeriesFixer_OneDeletedSeriesTwoNames(t *testing.T) {
	l := newMSLibrary(t)
	same := l.book(msBook{title: "Night Falls", series: l.dead, number: 1, tagSeries: "Lanterns"})
	l.book(msBook{title: "Day Breaks", series: l.dead, number: 2, tagSeries: "The Lanterns"})
	one := l.book(msBook{title: "Ember", series: l.dead2, number: 1, tagSeries: "Kindling"})
	other := l.book(msBook{title: "Ash", series: l.dead2, number: 2, tagSeries: "Bonfire"})
	_, rows := l.plan()
	assert.True(t, msNoOtherDoubt(rows[same]), rows[same].Reason)
	for _, id := range []string{one, other} {
		assert.Equal(t, repairs.RiskReview, rows[id].Risk)
		assert.Contains(t, rows[id].Reason, "Bonfire")
	}
}

// Another book's title is offered as a series only for review, and so is a
// place that a crowd of books would share.
func TestMissingSeriesFixer_AmongTheRows(t *testing.T) {
	l := newMSLibrary(t)
	l.book(msBook{title: "The Innocent Pier"})
	second := l.book(msBook{title: "The Awakened Pier", series: l.dead, number: 2, tagSeries: "The Innocent Pier"})
	// A series of several books may be named after one of them.
	real := l.series("The First Lantern")
	for i, title := range []string{"The First Lantern", "Night Falls", "Day Breaks"} {
		l.book(msBook{title: title, series: real, number: i + 1})
	}
	fourth := l.book(msBook{title: "Dusk", series: l.dead3, number: 4, tagSeries: "The First Lantern"})
	var parts []string
	for i := range msCrowd {
		parts = append(parts, l.book(msBook{title: "Ember " + string(rune('A'+i)), series: l.dead2, tagSeries: "Kindling"}))
	}
	_, rows := l.plan()
	assert.Equal(t, repairs.RiskReview, rows[second].Risk)
	assert.Contains(t, rows[second].Reason, "another book of the author")
	assert.True(t, msNoOtherDoubt(rows[fourth]), rows[fourth].Reason)
	for _, id := range parts {
		assert.Contains(t, rows[id].Reason, "parts of one book")
	}
}

// File names use other colons, which the tag of the test library cannot hold.
func TestMSWithoutTitle_OtherColons(t *testing.T) {
	for _, colon := range []string{":", "\uA789", "\uFF1A"} {
		got, ok := msWithoutTitle("Low Tide"+colon+" Harbour", "The Low Tide")
		assert.True(t, ok, colon)
		assert.Equal(t, "Harbour", got)
	}
	_, ok := msWithoutTitle("Low Tide: The", "Low Tide")
	assert.False(t, ok, "what is left is no name")
}

// Rows that spell one series differently get one spelling, so that an apply makes
// one series: that of the author's own row, else the one most rows have.
func TestMissingSeriesFixer_OneSpelling(t *testing.T) {
	l := newMSLibrary(t)
	// Two rows of one name: the one with more books stands.
	little, big := l.series("The Harbour"), l.series("Harbour Series")
	l.book(msBook{title: "Low Tide", series: little, number: 1})
	l.book(msBook{title: "High Tide", series: big, number: 2})
	l.book(msBook{title: "Spring Tide", series: big, number: 3})
	known := l.book(msBook{title: "Neap Tide", series: l.dead, number: 4, tagSeries: "Harbour"})
	exact := l.book(msBook{title: "Ebb Tide", series: l.dead, number: 5, tagSeries: "The Harbour"})
	one := l.book(msBook{title: "Night Falls", series: l.dead2, number: 1, tagSeries: "Lanterns"})
	two := l.book(msBook{title: "Day Breaks", series: l.dead3, number: 2, tagSeries: "The Lanterns Series"})
	three := l.book(msBook{title: "Dusk", series: l.dead3, number: 3, tagSeries: "Lanterns"})
	res, rows := l.plan()
	for id, want := range map[string]string{known: "Harbour Series", exact: "Harbour Series", one: "Lanterns", two: "Lanterns", three: "Lanterns"} {
		assert.Equal(t, want, rows[id].Proposed["series"], rows[id].Title)
		assert.True(t, msNoOtherDoubt(rows[id]), rows[id].Reason)
	}
	// The apply decides each row again and must come to the same.
	out := l.apply(res, known, exact, one, two, three)
	require.Equal(t, 5, out.Applied, "%+v", out)
	ids := map[int]int{}
	for _, id := range []string{known, exact, one, two, three} {
		b, err := l.st.GetBookByID(id)
		require.NoError(t, err)
		ids[*b.SeriesID]++
	}
	assert.Equal(t, 2, ids[big])
	assert.Len(t, ids, 2, "one series for the harbour books and one for the lanterns")
}

// msNoOtherDoubt reports a row whose only doubt is that no other source than the
// tags names the series.
func msNoOtherDoubt(r repairs.Row) bool {
	return r.Risk == repairs.RiskReview && strings.HasSuffix(r.Reason, "; check it: "+msOnlyTags)
}

// A series the owner sorts by hand is left alone, also when only the tags tell.
func TestMissingSeriesFixer_OwnerManualByName(t *testing.T) {
	l := newMSLibrary(t)
	id := l.book(msBook{title: "Low Tide", series: l.dead, tagSeries: "Doctor Who"})
	_, rows := l.plan()
	assert.Equal(t, repairs.SkipOwnerManual, rows[id].Skipped)
	assert.False(t, rows[id].Applicable())
}
