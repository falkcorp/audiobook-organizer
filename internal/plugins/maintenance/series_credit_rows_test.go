// file: internal/plugins/maintenance/series_credit_rows_test.go
// guid: f25d60c5-8345-48e3-93cb-11b31b89ea0a

package maintenance

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

type creditLibrary struct {
	*ansLibrary
	n int
}

func newCreditLibrary(t *testing.T) *creditLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &creditLibrary{ansLibrary: &ansLibrary{st: st}}
}

func (l *creditLibrary) series(t *testing.T, name string) int {
	t.Helper()
	s, err := l.st.CreateSeries(name, nil)
	require.NoError(t, err)
	return s.ID
}

func (l *creditLibrary) book(t *testing.T, title, narrator string, seriesID int, seq *int) string {
	t.Helper()
	l.n++
	a, err := l.st.CreateAuthor("Alice Walkerton")
	require.NoError(t, err)
	b, err := l.st.CreateBook(&database.Book{Title: title, AuthorID: &a.ID, Narrator: &narrator, SeriesID: &seriesID,
		SeriesSequence: seq, FilePath: "/srv/library/credit" + strconv.Itoa(l.n) + ".m4b", Format: "m4b"})
	require.NoError(t, err)
	return b.ID
}

func TestAuthorNamedSeriesFixer_NarratorCreditSeries(t *testing.T) {
	l := newCreditLibrary(t)
	one := 1
	add := func(series, title, narrator string) string {
		return l.book(t, title, narrator, l.series(t, series), &one)
	}

	clear := map[string]string{
		"bare":       add("read by narrator", "read by narrator", ""),
		"named":      add("read by Sierra Kline", "Reborn as the Black Knight", ""),
		"long":       add("A Shade Closer - Ellake - read by narrator", "read by narrator", ""),
		"no such":    add("read by Vladimir Gotleib (Elirm)", "read by Vladimir Gotleib (Elirm)", ""),
		"title same": add("read by Cathfach", "read by Cathfach", ""),
		"narrator":   add("Consider Phlebas Read by Peter Kenny", "Culture 01", "Peter Kenny"),
		"one title":  add("'Salem's Lot (read by Richard Nazarewich)", "'Salem's Lot", ""),
	}
	// "The Tower Series" and "Rune Seeker" are real series of the library.
	tower := l.series(t, "The Tower Series")
	real := l.book(t, "Arcanist", "", tower, &one)
	l.series(t, "Rune Seeker")
	potter := l.series(t, "Harry Potter (Narrated by Stephen Fry)")
	held := map[string]string{
		add("read by Seth Ring (Tower)", "read by Seth Ring (Tower)", ""):             ansSkipNamesSeries,
		add("Rune Seeker 6 - J.M. Clarke - read by narrator", "read by narrator", ""): ansSkipNamesSeries,
		l.book(t, "Harry Potter and the Philosopher's Stone", "", potter, &one):       ansSkipNamesSeries,
		l.book(t, "Harry Potter and the Chamber of Secrets", "", potter, nil):         ansSkipNamesSeries,
		add("Read by Moonlight", "Vampire Hearts", "Joe Smith"):                       ansSkipCreditUnproven,
	}
	locked := add("read by narrator_copy1", "Locked One", "")
	require.NoError(t, l.st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked,
		Field: database.FieldKeySeriesName, OverrideLocked: true, UpdatedAt: time.Now()}))
	held[locked] = junkSkipUserLocked

	f := newAuthorNamedSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}})
	rows := l.plan(t, f)
	for why, id := range clear {
		r, ok := rows[id]
		require.True(t, ok, why)
		assert.Empty(t, r.Skipped, "%s: %s", why, r.SkipReason)
		assert.Equal(t, narratorCreditSeriesClass, r.Class, why)
		assert.Equal(t, "Alice Walkerton", r.Author, why)
		assert.Equal(t, "", r.Proposed["series"], why)
	}
	for id, want := range held {
		r, ok := rows[id]
		require.True(t, ok, want)
		assert.Equal(t, want, r.Skipped, r.Current["series"])
	}
	assert.Len(t, rows, len(clear)+len(held))
	assert.NotContains(t, rows, real)
}

// An author row can carry the same credit as the series ("read by Dirk
// Maggs"): the book is one row, not two.
func TestAuthorNamedSeriesFixer_CreditIsAlsoAnAuthorRow(t *testing.T) {
	l := newCreditLibrary(t)
	// The store refuses the credit as a new author; older rows hold it. This
	// name has the same letters.
	a, err := l.st.CreateAuthor("Readbydirk Maggs")
	require.NoError(t, err)
	sid := l.series(t, "read by Dirk Maggs")
	for i, title := range []string{"The Trial", "Another Book"} {
		id := l.book(t, title, "", sid, nil)
		_, err = l.st.ModifyBook(id, func(b *database.Book) error {
			b.AuthorID = &a.ID
			if i == 1 {
				b.SeriesID = nil
			}
			return nil
		})
		require.NoError(t, err)
	}
	f := newAuthorNamedSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}})
	rows, err := f.Plan(context.Background(), nil, &fakeReporter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, narratorCreditSeriesClass, rows[0].Class)
}

func TestAuthorNamedSeriesFixer_NarratorCreditApply(t *testing.T) {
	l := newCreditLibrary(t)
	one, two := 1, 2
	sid := l.series(t, "read by narrator")
	a, b := l.book(t, "read by narrator", "", sid, &one), l.book(t, "Second", "", sid, &two)
	moved := l.book(t, "Third", "", sid, nil)
	deps := &ansEnqueueDeps{fakeDeps: fakeDeps{store: l.st}}
	f := newAuthorNamedSeriesFixer(&Plugin{deps: deps})
	res, err := repairs.RunPlan(context.Background(), f, nil, repairs.PlanDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	_, err = l.st.ModifyBook(moved, func(b *database.Book) error { b.SeriesSequence = &two; return nil })
	require.NoError(t, err)

	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-credit")
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{a, b, moved}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: "op-credit"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	assert.Equal(t, 1, out.ChangedSincePlan)
	for _, id := range []string{a, b} {
		got, err := l.st.GetBookByID(id)
		require.NoError(t, err)
		assert.Nil(t, got.SeriesID)
		assert.Nil(t, got.SeriesSequence)
	}
	s, err := l.st.GetSeriesByID(sid)
	require.NoError(t, err)
	require.NotNil(t, s, "the emptied series row stays for the undo")
}

// Every live version is a row, not only the main one: a junk series left on a
// second version comes back as soon as that version is made the main one.
func TestAuthorNamedSeriesFixer_NarratorCreditOtherVersions(t *testing.T) {
	l := newCreditLibrary(t)
	sid := l.series(t, "read by narrator")
	main, other := l.book(t, "Main", "", sid, nil), l.book(t, "Other", "", sid, nil)
	no := false
	_, err := l.st.ModifyBook(other, func(b *database.Book) error { b.IsPrimaryVersion = &no; return nil })
	require.NoError(t, err)

	deps := &ansEnqueueDeps{fakeDeps: fakeDeps{store: l.st}}
	f := newAuthorNamedSeriesFixer(&Plugin{deps: deps})
	res, err := repairs.RunPlan(context.Background(), f, nil, repairs.PlanDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	require.Len(t, res.Rows, 2)

	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-versions")
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{main, other}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: "op-versions"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	got, err := l.st.GetBookByID(other)
	require.NoError(t, err)
	assert.Nil(t, got.SeriesID)
	// Only the main version is worth a metadata search.
	require.Len(t, deps.params, 1)
	assert.Equal(t, []string{main}, deps.params[0].(metabatch.FetchOpParams).BookIDs)
}

// A name that points at a real series anywhere ahead of its credit is held,
// also when each of the books sharing it has its own copy of the series row.
func TestAuthorNamedSeriesFixer_NarratorCreditHints(t *testing.T) {
	l := newCreditLibrary(t)
	for _, s := range []string{"The Bowl of Souls", "Alison Brownstone"} {
		l.series(t, s)
	}
	other, err := l.st.CreateAuthor("Joan Rowe")
	require.NoError(t, err)
	potter := "Harry Potter (Narrated by Stephen Fry)"
	second, err := l.st.CreateSeries(potter, &other.ID)
	require.NoError(t, err)
	first := l.series(t, potter)
	require.NotEqual(t, first, second.ID)
	ids := []string{
		l.book(t, "read by narrator", "", l.series(t, "The Ogre Apprentice - The Bowl of Souls 1-12 - read by narrator"), nil),
		l.book(t, "Fatal Forty", "", l.series(t, "Fatal Forty - Alison Brownstone By Judith Berens - read by narrator"), nil),
		l.book(t, "The Philosopher's Stone", "", first, nil),
		l.book(t, "The Chamber of Secrets", "", second.ID, nil),
	}
	rows := l.plan(t, newAuthorNamedSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}}))
	for _, id := range ids {
		assert.Equal(t, ansSkipNamesSeries, rows[id].Skipped, rows[id].Current["series"])
	}
}

// Two versions of one book under slightly different titles share no series.
func TestAuthorNamedSeriesFixer_NarratorCreditVersionsAreOneBook(t *testing.T) {
	l := newCreditLibrary(t)
	sid := l.series(t, "Tower Fall (read by Jane Doe)")
	group := "group-1"
	ids := []string{l.book(t, "The Tower Falls", "", sid, nil), l.book(t, "Tower Falling", "", sid, nil),
		l.book(t, "read by narrator", "", sid, nil)}
	for _, id := range ids[:2] {
		_, err := l.st.ModifyBook(id, func(b *database.Book) error { b.VersionGroupID = &group; return nil })
		require.NoError(t, err)
	}
	rows := l.plan(t, newAuthorNamedSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}}))
	for _, id := range ids {
		assert.Empty(t, rows[id].Skipped, rows[id].SkipReason)
	}
}
