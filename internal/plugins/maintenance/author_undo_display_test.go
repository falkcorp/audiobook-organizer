// file: internal/plugins/maintenance/author_undo_display_test.go
// guid: ab2fcee7-0fe3-46e2-b18e-a44b89c2e157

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
)

// showAuthorAs stores the display copy of a book's author on its own, so it
// disagrees with the record AuthorID names (nil: the row holds no copy).
func showAuthorAs(t *testing.T, s *database.PebbleStore, id string, shown *database.Author) {
	t.Helper()
	_, err := s.ModifyBook(id, func(b *database.Book) error {
		b.Author = shown
		return nil
	})
	require.NoError(t, err)
}

func shownAuthor(t *testing.T, s *database.PebbleStore, id string) *database.Author {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b.Author
}

// The undo of an author repair puts back the name the book displayed, also
// when that name was not the one its author link points at.
func TestJunkAuthorFixer_RevertRestoresTheDisplayedAuthor(t *testing.T) {
	f := newJunkFixture(t)
	f.author("Charles Dickens")
	linked := "The Old Curiosity Shop, Flo Gibson"
	id := f.book(junkBookSpec{title: "The Old Curiosity Shop", path: "/lib/shop", author: linked})
	bare := f.book(junkBookSpec{title: "Hard Times", path: "/lib/hard", author: linked})
	shown := &database.Author{ID: f.author("Flo Gibson"), Name: "Flo Gibson"}
	showAuthorAs(t, f.s, id, shown)
	showAuthorAs(t, f.s, bare, nil)

	raw, err := json.Marshal(junkAuthorParams{Books: []givenAuthor{{BookID: id, From: linked, To: "Charles Dickens"},
		{BookID: bare, From: linked, To: "Charles Dickens"}}})
	require.NoError(t, err)
	res, err := repairrun.Plan(context.Background(), f.fixer, raw, repairrun.Deps{Guard: f.s})
	require.NoError(t, err)
	plan := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairrun.Apply(context.Background(), f.fixer, &plan, "plan-1", []string{id, bare}, repairrun.Deps{Guard: f.s, Writer: w, OpID: junkTestOpID})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, "Charles Dickens", shownAuthor(t, f.s, id).Name)

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, f.author(linked), *f.primary(id))
	require.Equal(t, shown, shownAuthor(t, f.s, id))
	require.Nil(t, shownAuthor(t, f.s, bare), "no stored copy before, none after")
}

func TestSwappedTitleAuthorFixer_RevertRestoresTheDisplayedAuthor(t *testing.T) {
	l := newSwapLib(t)
	l.populate()
	shown := &database.Author{ID: 987654, Name: "Flo Gibson"}
	showAuthorAs(t, l.store, l.ids["swap"], shown)
	plan, rows := l.plan()
	out := l.apply(plan, []string{rows["swap"].RowID})
	require.Equal(t, 1, out.Applied, "outcomes %v", out.ByOutcome)
	require.NotEqual(t, shown, l.book("swap").Author)

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation(swapTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, shown, l.book("swap").Author)
}

func TestCombinedAuthorFixer_RevertRestoresTheDisplayedAuthor(t *testing.T) {
	l := newCombinedLib(t)
	l.populate()
	shown := &database.Author{ID: 987654, Name: "Flo Gibson"}
	showAuthorAs(t, l.store, l.ids["only"], shown)
	plan, rows := l.plan()
	out := l.apply(plan, []string{rows["only"].RowID})
	require.Equal(t, 1, out.Applied, "outcomes %v", out.ByOutcome)
	require.NotEqual(t, shown, shownAuthor(t, l.store, l.ids["only"]))

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation(combinedTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, shown, shownAuthor(t, l.store, l.ids["only"]))
}
