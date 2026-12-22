// file: internal/publishermerge/publishermerge_test.go
// guid: c756f547-57bf-4c9a-a51f-44e302901202

package publishermerge_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbtest "github.com/falkcorp/audiobook-organizer/internal/books/store/storetest"
	"github.com/falkcorp/audiobook-organizer/internal/publishermerge"
)

func addBook(t *testing.T, st *database.PebbleStore, title, pub string) string {
	t.Helper()
	b := &database.Book{Title: title, FilePath: "/lib/" + title + ".m4b"}
	if pub != "" {
		b.Publisher = &pub
	}
	got, err := st.CreateBook(b)
	require.NoError(t, err)
	return got.ID
}

func pubOf(t *testing.T, st *database.PebbleStore, id string) string {
	t.Helper()
	b, err := st.GetBookByID(id)
	require.NoError(t, err)
	if b.Publisher == nil {
		return ""
	}
	return *b.Publisher
}

func pubID(t *testing.T, st *database.PebbleStore, name string) int {
	t.Helper()
	p, err := st.FindPublisher(name)
	require.NoError(t, err)
	require.NotNil(t, p, name)
	return p.ID
}

type lib struct {
	st                     *database.PebbleStore
	t1, t2, t3, t4, podium string
}

// seed writes the books before the records exist, as prod's were, then
// reconciles.
func seed(t *testing.T) lib {
	t.Helper()
	st := dbtest.NewStore(t)
	l := lib{st: st}
	l.t1 = addBook(t, st, "one", "Tantor Audio")
	l.t2 = addBook(t, st, "two", "Tantor Audio")
	l.t3 = addBook(t, st, "three", "Tantor Media, Inc.")
	l.t4 = addBook(t, st, "four", "TANTOR AUDIO")
	l.podium = addBook(t, st, "five", "Podium Audio")
	addBook(t, st, "six", "Unknown")
	addBook(t, st, "seven", "")
	rep, err := st.ReconcilePublishers(context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, rep.Created, "Tantor Audio, Tantor Media, Podium; no record for Unknown")
	return l
}

func TestReconcile_NamesAfterTheMostUsedSpellingAndIsIdempotent(t *testing.T) {
	l := seed(t)
	p, err := l.st.FindPublisher("tantor audio")
	require.NoError(t, err)
	require.Equal(t, "Tantor Audio", p.Name)
	require.Equal(t, "TANTOR AUDIO", pubOf(t, l.st, l.t4), "the reconcile changes no book")
	rep, err := l.st.ReconcilePublishers(context.Background())
	require.NoError(t, err)
	require.Zero(t, rep.Created)
}

func TestFindDuplicates(t *testing.T) {
	l := seed(t)
	groups, total, err := publishermerge.FindDuplicates(l.st)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Len(t, groups, 1, "Podium is written one way")
	g := groups[0]
	require.Equal(t, "Tantor Audio", g.Canonical.Name)
	require.Equal(t, 4, g.BookCount)
	require.Len(t, g.Canonical.Written, 2)
	require.Len(t, g.Variants, 1)
	require.False(t, g.Exact, "Audio against Media needs a look")
}

func TestMerge_RespellsBooksHoldsForNewOnesAndUndoes(t *testing.T) {
	l := seed(t)
	ctx := context.Background()
	keep, lose := pubID(t, l.st, "Tantor Audio"), pubID(t, l.st, "Tantor Media, Inc.")
	res, err := publishermerge.Merge(ctx, l.st, "op-pub", keep, []int{lose}, "Tantor", publishermerge.Options{})
	require.NoError(t, err)
	require.Empty(t, res.Failures)
	require.Equal(t, 1, res.Merged)
	require.Equal(t, 4, res.BooksUpdated)
	for _, id := range []string{l.t1, l.t2, l.t3, l.t4} {
		require.Equal(t, "Tantor", pubOf(t, l.st, id))
	}
	require.Equal(t, "Podium Audio", pubOf(t, l.st, l.podium))

	require.Equal(t, "Tantor", pubOf(t, l.st, addBook(t, l.st, "new", "TANTOR MEDIA INC")), "an import with an old spelling")
	_, err = l.st.ModifyBook(l.podium, func(b *database.Book) error { b.Publisher = new("Tantor Audio"); return nil })
	require.NoError(t, err)
	require.Equal(t, "Tantor", pubOf(t, l.st, l.podium), "an edit with an old spelling")

	again, err := publishermerge.Merge(ctx, l.st, "op-pub-2", keep, []int{lose}, "Tantor", publishermerge.Options{})
	require.NoError(t, err)
	require.Zero(t, again.Merged)
	require.Zero(t, again.BooksUpdated)

	_, err = audiobooks.NewRevertService(l.st).RevertOperation("op-pub")
	require.NoError(t, err)
	require.Equal(t, "Tantor Audio", pubOf(t, l.st, l.t1))
	require.Equal(t, "Tantor Media, Inc.", pubOf(t, l.st, l.t3))
	require.Equal(t, "TANTOR AUDIO", pubOf(t, l.st, l.t4))
	require.Equal(t, keep, pubID(t, l.st, "Tantor Audio"))
	require.Equal(t, lose, pubID(t, l.st, "Tantor Media, Inc."), "the merged-away record is back under its id")
	gone, err := l.st.FindPublisher("Tantor")
	require.NoError(t, err)
	require.Nil(t, gone)
}

func TestMerge_UndoLeavesALaterEditAndALaterMergeAlone(t *testing.T) {
	l := seed(t)
	ctx := context.Background()
	keep, lose := pubID(t, l.st, "Tantor Audio"), pubID(t, l.st, "Tantor Media, Inc.")
	_, err := publishermerge.Merge(ctx, l.st, "op-a", keep, []int{lose}, "", publishermerge.Options{})
	require.NoError(t, err)
	_, err = l.st.ModifyBook(l.t3, func(b *database.Book) error { b.Publisher = new("Audible Studios"); return nil })
	require.NoError(t, err)
	_, err = publishermerge.Merge(ctx, l.st, "op-b", keep, []int{pubID(t, l.st, "Podium Audio")}, "", publishermerge.Options{})
	require.NoError(t, err)

	_, _ = audiobooks.NewRevertService(l.st).RevertOperation("op-a")
	require.Equal(t, "Audible Studios", pubOf(t, l.st, l.t3))
	require.Equal(t, keep, pubID(t, l.st, "Podium Audio"), "op-b's merge stands")
}

func TestMerge_RefusesANameAnotherPublisherOwns(t *testing.T) {
	l := seed(t)
	_, err := publishermerge.Merge(context.Background(), l.st, "op", pubID(t, l.st, "Tantor Audio"), nil, "Podium Audio", publishermerge.Options{})
	require.ErrorContains(t, err, "merge that one too")
	require.Equal(t, "Tantor Audio", pubOf(t, l.st, l.t1))
}

func TestPublishers_SurviveReopen(t *testing.T) {
	dir := t.TempDir()
	st, err := database.NewPebbleStore(dir)
	require.NoError(t, err)
	addBook(t, st, "one", "Tantor Audio")
	addBook(t, st, "two", "Tantor Media")
	_, err = st.ReconcilePublishers(context.Background())
	require.NoError(t, err)
	keep := pubID(t, st, "Tantor Audio")
	_, err = publishermerge.Merge(context.Background(), st, "op", keep, []int{pubID(t, st, "Tantor Media")}, "", publishermerge.Options{})
	require.NoError(t, err)
	require.NoError(t, st.Close())

	st, err = database.NewPebbleStore(dir)
	require.NoError(t, err)
	defer func() { _ = st.Close() }()
	require.Equal(t, keep, pubID(t, st, "Tantor Media"))
	require.Equal(t, "Tantor Audio", pubOf(t, st, addBook(t, st, "three", "tantor media")), "before this boot's reconcile")
}
