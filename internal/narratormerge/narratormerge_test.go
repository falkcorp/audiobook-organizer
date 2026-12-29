// file: internal/narratormerge/narratormerge_test.go
// guid: aa00fe24-ec49-4942-87b2-56a9ea9415c6

package narratormerge_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/narratormerge"
)

type fixture struct {
	st                 *database.PebbleStore
	dotted, spaced, kr *database.Narrator
	b1, b2, b3         string
}

func strp(s string) *string { return &s }

func seed(t *testing.T) fixture {
	t.Helper()
	st := dbtest.NewStore(t)
	mk := func(name string) *database.Narrator {
		n, err := st.CreateNarrator(name)
		require.NoError(t, err)
		return n
	}
	f := fixture{st: st, dotted: mk("R.C. Bray"), spaced: mk("R. C. Bray"), kr: mk("Kate Reading")}
	require.NotEqual(t, f.dotted.ID, f.spaced.ID, "fixture: two records")
	book := func(title, text string, ids ...int) string {
		b, err := st.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title + ".m4b", Narrator: strp(text)})
		require.NoError(t, err)
		rows := make([]database.BookNarrator, len(ids))
		for i, id := range ids {
			rows[i] = database.BookNarrator{BookID: b.ID, NarratorID: id, Role: "narrator", Position: i}
		}
		require.NoError(t, st.SetBookNarrators(b.ID, rows))
		return b.ID
	}
	f.b1 = book("One", "R. C. Bray", f.spaced.ID)
	f.b2 = book("Two", "R.C. Bray, R. C. Bray", f.dotted.ID, f.spaced.ID)
	f.b3 = book("Three", "Kate Reading & R. C. Bray", f.kr.ID, f.spaced.ID)
	return f
}

func narrIDs(t *testing.T, st *database.PebbleStore, bookID string) []int {
	t.Helper()
	rows, err := st.GetBookNarrators(bookID)
	require.NoError(t, err)
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = r.NarratorID
	}
	return out
}

func tagMark(t *testing.T, st *database.PebbleStore, bookID string) *time.Time {
	t.Helper()
	b, err := st.GetBookByID(bookID)
	require.NoError(t, err)
	return b.MetadataUpdatedAt
}

func narrText(t *testing.T, st *database.PebbleStore, bookID string) string {
	t.Helper()
	b, err := st.GetBookByID(bookID)
	require.NoError(t, err)
	if b.Narrator == nil {
		return ""
	}
	return *b.Narrator
}

func TestFindDuplicates_GroupsSpellings(t *testing.T) {
	f := seed(t)
	groups, total, err := narratormerge.FindDuplicates(f.st)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Len(t, groups, 1)
	g := groups[0]
	require.Equal(t, f.spaced.ID, g.Canonical.ID, "most books is the suggested keeper")
	require.Equal(t, 3, g.Canonical.BookCount)
	require.Len(t, g.Variants, 1)
	require.Equal(t, f.dotted.ID, g.Variants[0].ID)
}

func TestGroup0_AccentFormsAndLastFirst(t *testing.T) {
	ns := []database.Narrator{
		{ID: 1, Name: "Ram\u00f3n de Ocampo"},
		{ID: 2, Name: "Ramo\u0301n de Ocampo"},
		{ID: 3, Name: "Ramon de Ocampo"},
		{ID: 4, Name: "Bray, R.C."},
		{ID: 5, Name: "R.C. Bray"},
		{ID: 6, Name: "Someone Else"},
	}
	groups := narratormerge.Group0(ns, map[int]int{1: 41, 2: 12, 3: 1, 5: 168})
	require.Len(t, groups, 2)
	require.Equal(t, 5, groups[0].Canonical.ID)
	require.Equal(t, 4, groups[0].Variants[0].ID)
	require.Equal(t, 1, groups[1].Canonical.ID)
	require.Len(t, groups[1].Variants, 2)
	require.False(t, groups[0].Exact, "Last, First is a looser match")
	require.True(t, groups[1].Exact, "accent forms fold to one key")
}

func TestGroup0_SkipsPlaceholders(t *testing.T) {
	ns := []database.Narrator{
		{ID: 1, Name: "narrator"},
		{ID: 2, Name: "No narrator"},
		{ID: 3, Name: "Unknown"},
		{ID: 4, Name: "Narrator unknown"},
		{ID: 5, Name: "Unknown Narrator"},
	}
	require.Empty(t, narratormerge.Group0(ns, map[int]int{1: 3, 2: 2, 3: 1}))
}

func TestReplaceNarratorText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"R. C. Bray", "R.C. Bray"},
		{"R.C. Bray, R. C. Bray", "R.C. Bray"},
		{"Kate Reading & R. C. Bray", "Kate Reading, R.C. Bray"},
		{"Read by Someone", "Read by Someone"},
		{"", ""},
	}
	for _, c := range cases {
		require.Equal(t, c.want, narratormerge.ReplaceNarratorText(c.in, "R. C. Bray", "R.C. Bray"), c.in)
	}
}

func TestMerge_RewritesBooksDeletesLoserAndUndoes(t *testing.T) {
	f := seed(t)
	ctx := context.Background()
	res, err := narratormerge.Merge(ctx, f.st, "op-narr-merge", f.dotted.ID, []int{f.spaced.ID, f.dotted.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.Empty(t, res.Failures)
	require.Equal(t, 1, res.Requested, "the keeper in the list is ignored")
	require.Equal(t, 1, res.Merged)
	require.Equal(t, 3, res.BooksUpdated)

	require.Equal(t, []int{f.dotted.ID}, narrIDs(t, f.st, f.b1))
	require.Equal(t, []int{f.dotted.ID}, narrIDs(t, f.st, f.b2), "a book crediting both keeps one")
	require.Equal(t, []int{f.kr.ID, f.dotted.ID}, narrIDs(t, f.st, f.b3), "order kept")
	require.Equal(t, "R.C. Bray", narrText(t, f.st, f.b1))
	require.Equal(t, "R.C. Bray", narrText(t, f.st, f.b2))
	require.Equal(t, "Kate Reading, R.C. Bray", narrText(t, f.st, f.b3))
	gone, err := f.st.GetNarratorByID(f.spaced.ID)
	require.NoError(t, err)
	require.Nil(t, gone)
	merged := tagMark(t, f.st, f.b1)
	require.NotNil(t, merged, "the files name the merged-away narrator")

	again, err := narratormerge.Merge(ctx, f.st, "op-narr-merge-2", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.Equal(t, 1, again.AlreadyGone)
	require.Zero(t, again.BooksUpdated)

	_, err = audiobooks.NewRevertService(f.st).RevertOperation("op-narr-merge")
	require.NoError(t, err)
	back, err := f.st.GetNarratorByID(f.spaced.ID)
	require.NoError(t, err)
	require.NotNil(t, back, "the merged-away narrator is back under its id")
	require.True(t, tagMark(t, f.st, f.b1).After(*merged), "the undo reaches the files too")
	require.Equal(t, "R. C. Bray", back.Name)
	require.Equal(t, []int{f.spaced.ID}, narrIDs(t, f.st, f.b1))
	require.Equal(t, []int{f.dotted.ID, f.spaced.ID}, narrIDs(t, f.st, f.b2))
	require.Equal(t, []int{f.kr.ID, f.spaced.ID}, narrIDs(t, f.st, f.b3))
	require.Equal(t, "Kate Reading & R. C. Bray", narrText(t, f.st, f.b3))
	byName, err := f.st.GetNarratorByName("R. C. Bray")
	require.NoError(t, err)
	require.NotNil(t, byName)
	require.Equal(t, f.spaced.ID, byName.ID)
}

func TestMerge_RevertRefusesALaterEdit(t *testing.T) {
	f := seed(t)
	_, err := narratormerge.Merge(context.Background(), f.st, "op-narr-merge", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.NoError(t, f.st.SetBookNarrators(f.b1, []database.BookNarrator{{BookID: f.b1, NarratorID: f.kr.ID, Role: "narrator"}}))
	_, _ = audiobooks.NewRevertService(f.st).RevertOperation("op-narr-merge")
	require.Equal(t, []int{f.kr.ID}, narrIDs(t, f.st, f.b1), "a later edit is not overwritten")
	require.Equal(t, []int{f.dotted.ID, f.spaced.ID}, narrIDs(t, f.st, f.b2), "other books still go back")
}

// A purged book can leave its book_narrators row behind. It must not stop the
// merge (prod, 2026-12-22: "still credited on 10 book(s), not deleted").
func TestMerge_ClearsCreditsOfBooksThatAreGone(t *testing.T) {
	f := seed(t)
	const ghost = "01GHOSTBOOK000000000000000"
	require.NoError(t, f.st.SetBookNarrators(ghost, []database.BookNarrator{
		{BookID: ghost, NarratorID: f.kr.ID, Role: "narrator"},
		{BookID: ghost, NarratorID: f.spaced.ID, Role: "co-narrator", Position: 1},
	}))
	res, err := narratormerge.Merge(context.Background(), f.st, "op-ghost", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.Empty(t, res.Failures)
	require.Equal(t, 1, res.Merged)
	require.Equal(t, 1, res.OrphansCleared)
	require.Equal(t, 3, res.BooksUpdated, "a gone book is not an updated book")
	require.Equal(t, []int{f.kr.ID}, narrIDs(t, f.st, ghost), "only the merged-away credit goes")

	_, err = audiobooks.NewRevertService(f.st).RevertOperation("op-ghost")
	require.NoError(t, err)
	require.Equal(t, []int{f.spaced.ID}, narrIDs(t, f.st, f.b1), "the books that exist are put back")
}

// Books that spell the name the old way in text only: linked to the keeper by
// the store's fold lookup, or to nobody.
func TestMerge_RespellsTextOnlyBooks(t *testing.T) {
	f := seed(t)
	ctx := context.Background()
	mk := func(title, text string, rows ...database.BookNarrator) string {
		b, err := f.st.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title + ".m4b", Narrator: strp(text)})
		require.NoError(t, err)
		require.NoError(t, f.st.SetBookNarrators(b.ID, rows))
		return b.ID
	}
	linked := mk("Linked", "R. C. Bray", database.BookNarrator{NarratorID: f.dotted.ID, Role: "narrator"})
	bare := mk("Bare", "Kate Reading & RC Bray")
	right := mk("Right", "Kate Reading & R.C. Bray")
	other := mk("Other", "R. D. Bray")

	res, err := narratormerge.Merge(ctx, f.st, "op-text", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.Empty(t, res.Failures)
	require.Equal(t, 2, res.TextOnlyUpdated)
	require.Equal(t, 5, res.BooksUpdated)
	require.Equal(t, "R.C. Bray", narrText(t, f.st, linked))
	require.Equal(t, []int{f.dotted.ID}, narrIDs(t, f.st, linked))
	require.Equal(t, "Kate Reading, R.C. Bray", narrText(t, f.st, bare))
	require.Empty(t, narrIDs(t, f.st, bare), "the pass respells text; it links nobody")
	require.Equal(t, "Kate Reading & R.C. Bray", narrText(t, f.st, right), "a right spelling is not rewritten")
	require.Equal(t, "R. D. Bray", narrText(t, f.st, other))

	_, err = audiobooks.NewRevertService(f.st).RevertOperation("op-text")
	require.NoError(t, err)
	require.Equal(t, "R. C. Bray", narrText(t, f.st, linked))
	require.Equal(t, "Kate Reading & RC Bray", narrText(t, f.st, bare))

	// Repeating a merge whose narrators are gone still finishes the text.
	_, err = narratormerge.Merge(ctx, f.st, "op-again-1", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	late := mk("Late", "R. C. Bray", database.BookNarrator{NarratorID: f.dotted.ID, Role: "narrator"})
	res, err = narratormerge.Merge(ctx, f.st, "op-again-2", f.dotted.ID, []int{f.spaced.ID}, narratormerge.Options{})
	require.NoError(t, err)
	require.Equal(t, 1, res.AlreadyGone)
	require.Equal(t, 1, res.TextOnlyUpdated)
	require.Equal(t, "R.C. Bray", narrText(t, f.st, late))
}
