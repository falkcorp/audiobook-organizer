// file: internal/plugins/maintenance/combined_author_applied_test.go
// guid: 98624148-a309-4a5b-a019-a0a5dafc416c

package maintenance

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// applied gives a book a standing Audible apply whose catalog entry lists authors.
func (l *combinedLib) applied(key, asin string, authors ...database.CatalogEntryAuthor) {
	applyMetadataForTest(l.t, l.store, l.ids[key], asin, authors...)
}

func applyMetadataForTest(t *testing.T, st *database.PebbleStore, bookID, asin string, authors ...database.CatalogEntryAuthor) {
	t.Helper()
	src := "audible"
	_, err := st.ModifyBook(bookID, func(b *database.Book) error {
		b.ASIN, b.MetadataSource = &asin, &src
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: bookID, Field: "title",
		ChangeType: "fetched", Source: "Audible", BatchID: "apply-" + bookID, ChangedAt: time.Now()}))
	_, err = database.NewCatalogStoreFromStore(st).UpsertEntries([]database.CatalogUpsert{{Entry: database.CatalogEntry{
		Provider: "audible", Marketplace: "us", ProviderID: asin, Title: bookID, Authors: authors}}}, "k")
	require.NoError(t, err)
}

func listedAuthor(name, asin string) database.CatalogEntryAuthor {
	return database.CatalogEntryAuthor{Name: name, ProviderAuthorID: asin}
}

const refusedRecord = "Zorkington, Travis Deverell"

func (l *combinedLib) refusedBook(key string) {
	l.author("Travis Deverell")
	l.book(key, "Zork "+key, refusedRecord, combinedLibRoot+key+"/a.m4b", credit{refusedRecord, "author", 0})
}

func (l *combinedLib) censusClasses(key string) []string {
	l.t.Helper()
	idx, err := buildCreditCensusIndex(l.store)
	require.NoError(l.t, err)
	b, err := l.store.GetBookByID(l.ids[key])
	require.NoError(l.t, err)
	join, err := l.store.GetBookAuthors(b.ID)
	require.NoError(l.t, err)
	classes, err := classifyCreditBook(idx, b, join, nil)
	require.NoError(l.t, err)
	return classes
}

func TestCombinedAuthorFixer_AppliedMetadataSettlesARefusedSplit(t *testing.T) {
	l := newCombinedLib(t)
	l.refusedBook("b")
	l.applied("b", "B00ZORK001", listedAuthor("Zorkington", ""), listedAuthor("Travis Deverell", ""))
	before := l.credits("b")
	plan, rows := l.plan()
	r := rows["b"]
	require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	require.Equal(t, combinedClassApplied, r.Class)
	require.Equal(t, repairs.RiskReview, r.Risk)
	require.Equal(t, "Zorkington (new author) @0, Travis Deverell @1", r.Proposed["credits"])

	require.Equal(t, 1, l.apply(plan, []string{r.RowID}).Applied)
	require.Equal(t, []string{"Zorkington@0/author", "Travis Deverell@1/author"}, l.credits("b"))
	require.Equal(t, "Zorkington", l.primary("b"))
	require.NotContains(t, l.censusClasses("b"), ccAuthorJoinCombined)

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation(combinedTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "revert: %+v", rev)
	require.Equal(t, before, l.credits("b"))
	require.Equal(t, refusedRecord, l.primary("b"))
}

func TestCombinedAuthorFixer_RefusedSplitWithoutMetadataSaysWhatIsMissing(t *testing.T) {
	l := newCombinedLib(t)
	l.refusedBook("b")
	_, rows := l.plan()
	require.Equal(t, combinedSkipSplitRefused, rows["b"].Skipped)
	require.Contains(t, rows["b"].SkipReason, "the book has no applied metadata")
}

func TestCombinedAuthorFixer_AppliedMetadataReplacesATitleShapedRecord(t *testing.T) {
	const title = "Jonathan Strange and Mr Norrell"
	l := newCombinedLib(t)
	l.author("Susanna Clarke")
	l.book("b", title, title, combinedLibRoot+"JSMN/a.m4b", credit{title, "author", 0})
	l.applied("b", "B00JSMN001", listedAuthor("Susanna Clarke", ""))
	plan, rows := l.plan()
	require.Equal(t, combinedClassApplied, rows["b"].Class, rows["b"].SkipReason)
	require.Equal(t, 1, l.apply(plan, []string{rows["b"].RowID}).Applied)
	require.Equal(t, []string{"Susanna Clarke@0/author"}, l.credits("b"))
	require.Equal(t, "Susanna Clarke", l.primary("b"))
}

func TestCombinedAuthorFixer_AListSharingNoNameWithTheRecordIsNotItsSplit(t *testing.T) {
	l := newCombinedLib(t)
	l.refusedBook("b")
	l.applied("b", "B00WRONG01", listedAuthor("Somebody Else", ""))
	_, rows := l.plan()
	require.Equal(t, combinedSkipSplitRefused, rows["b"].Skipped)
	require.Contains(t, rows["b"].SkipReason, "Somebody Else")
}

func TestCombinedAuthorFixer_ListedAuthorResolvesByASINBeforeName(t *testing.T) {
	l := newCombinedLib(t)
	l.refusedBook("b")
	renamed := l.author("Alexander Zork")
	_, err := l.store.AddAuthorASIN(renamed, "B000ZORK11")
	require.NoError(t, err)
	l.applied("b", "B00ZORK002", listedAuthor("Zorkington", "B000ZORK11"), listedAuthor("Travis Deverell", ""))
	plan, rows := l.plan()
	require.Equal(t, 1, l.apply(plan, []string{rows["b"].RowID}).Applied, rows["b"].SkipReason)
	require.Equal(t, []string{"Alexander Zork@0/author", "Travis Deverell@1/author"}, l.credits("b"))
}

func TestCombinedAuthorFixer_AppliedNamesakeIsHeld(t *testing.T) {
	t.Run("two records of the name", func(t *testing.T) {
		l := newCombinedLib(t)
		l.refusedBook("b")
		l.author("Mary-Ann Fox")
		l.author("Maryann Fox")
		l.applied("b", "B00ZORK003", listedAuthor("Maryann Fox", ""), listedAuthor("Travis Deverell", ""))
		_, rows := l.plan()
		require.Equal(t, swapSkipAmbiguousAuthor, rows["b"].Skipped, rows["b"].SkipReason)
	})
	t.Run("the record of the name is another Audible author", func(t *testing.T) {
		l := newCombinedLib(t)
		l.refusedBook("b")
		_, err := l.store.AddAuthorASIN(l.author("Travis Deverell"), "B000OTHER1")
		require.NoError(t, err)
		l.applied("b", "B00ZORK004", listedAuthor("Zorkington", ""), listedAuthor("Travis Deverell", "B000TRAV01"))
		_, rows := l.plan()
		require.Equal(t, swapSkipAmbiguousAuthor, rows["b"].Skipped, rows["b"].SkipReason)
	})
}

func TestCombinedAuthorFixer_AppliedMetadataNeverBeatsAUserLock(t *testing.T) {
	l := newCombinedLib(t)
	l.refusedBook("b")
	l.applied("b", "B00ZORK005", listedAuthor("Zorkington", ""), listedAuthor("Travis Deverell", ""))
	ov := "\"hand typed\""
	require.NoError(t, l.store.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: l.ids["b"],
		Field: database.FieldKeyAuthorName, OverrideLocked: true, OverrideValue: &ov}))
	_, rows := l.plan()
	require.Equal(t, junkSkipUserLocked, rows["b"].Skipped)
}

// Every book the credits backfill files under author_source_combined or
// author_join_combined has a row, including one with no credit list at all.
func TestCombinedAuthorFixer_ListsAnUncreditedCombinedAuthorID(t *testing.T) {
	l := newCombinedLib(t)
	l.author("Turner Tellborn")
	l.author("Marcus Sloss")
	rec := l.author("Turner Tellborn, Marcus Sloss")
	b, err := l.store.SeedLegacyUncreditedBookForTest(&database.Book{Title: "Legacy", Format: "m4b",
		FilePath: combinedLibRoot + "Legacy/a.m4b", AuthorID: &rec})
	require.NoError(t, err)
	l.ids["legacy"] = b.ID
	require.Empty(t, l.credits("legacy"))
	plan, rows := l.plan()
	require.True(t, rows["legacy"].Applicable(), rows["legacy"].SkipReason)
	require.Equal(t, 1, l.apply(plan, []string{b.ID}).Applied)
	require.Equal(t, []string{"Turner Tellborn@0/author", "Marcus Sloss@1/author"}, l.credits("legacy"))
	require.Equal(t, "Turner Tellborn", l.primary("legacy"))
}

// A name in the record that the book credits as its narrator is an author only
// when the applied metadata lists it (prod preview 2026-12-22: a reader became
// an author of the book they read).
func TestCombinedAuthorFixer_TheBooksNarratorIsNotSplitIntoAnAuthor(t *testing.T) {
	const record = "Philip Dorn, David Baker"
	l := newCombinedLib(t)
	l.author("Philip Dorn")
	l.author("David Baker")
	l.author("Cleo Writer")
	for _, key := range []string{"noproof", "listed", "coauthor", "clean"} {
		name := record
		if key == "clean" {
			name = "Philip Dorn, Cleo Writer"
		}
		l.book(key, "Book "+key, name, combinedLibRoot+key+"/a.m4b", credit{name, "author", 0})
		if key != "clean" {
			reader := "David Baker"
			_, err := l.store.ModifyBook(l.ids[key], func(b *database.Book) error { b.Narrator = &reader; return nil })
			require.NoError(t, err)
		}
	}
	l.applied("listed", "B00DORN001", listedAuthor("Philip Dorn", ""))
	l.applied("coauthor", "B00DORN002", listedAuthor("Philip Dorn", ""), listedAuthor("David Baker", ""))

	plan, rows := l.plan()
	require.Equal(t, combinedSkipNarrator, rows["noproof"].Skipped, "%+v", rows["noproof"])
	require.Contains(t, rows["noproof"].SkipReason, "David Baker")
	require.Equal(t, "Philip Dorn @0", rows["listed"].Proposed["credits"], "%+v", rows["listed"])
	require.Equal(t, repairs.RiskReview, rows["listed"].Risk)
	require.Equal(t, "Philip Dorn @0, David Baker @1", rows["coauthor"].Proposed["credits"])
	require.Equal(t, "Philip Dorn @0, Cleo Writer @1", rows["clean"].Proposed["credits"])

	require.Equal(t, 1, l.apply(plan, []string{rows["listed"].RowID}).Applied)
	require.Equal(t, []string{"Philip Dorn@0/author"}, l.credits("listed"))
}

// A name the library knows only as a narrator is held even when the book does not
// credit it, and a split never puts the book's narrator first.
func TestCombinedAuthorFixer_KnownReadersAreHeld(t *testing.T) {
	const record = "Philip Dorn, Rae Reader"
	l := newCombinedLib(t)
	l.author("Philip Dorn")
	_, err := l.store.CreateNarrator("Rae Reader")
	require.NoError(t, err)
	l.book("known", "Book known", record, combinedLibRoot+"known/a.m4b", credit{record, "author", 0})

	l.author("Louis Reads")
	const second = "Honor Writes, Louis Reads"
	l.author("Honor Writes")
	l.book("first", "Book first", second, combinedLibRoot+"first/a.m4b", credit{"Louis Reads", "author", 0}, credit{second, "author", 1})
	reader := "Louis Reads"
	_, err = l.store.ModifyBook(l.ids["first"], func(b *database.Book) error { b.Narrator = &reader; return nil })
	require.NoError(t, err)

	_, rows := l.plan()
	require.Equal(t, combinedSkipNarrator, rows["known"].Skipped, "%+v", rows["known"])
	require.Equal(t, combinedSkipNarrator, rows["first"].Skipped, "%+v", rows["first"])
	require.Contains(t, rows["first"].SkipReason, "main author")
}
