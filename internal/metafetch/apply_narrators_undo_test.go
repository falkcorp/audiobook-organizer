// file: internal/metafetch/apply_narrators_undo_test.go
// guid: f558a2a1-6eeb-45c3-8df1-14172ac5a72e

package metafetch

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func narratorUndoFixture(t *testing.T, credit string) (*database.PebbleStore, *Service, *database.Book) {
	t.Helper()
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	b := &database.Book{Title: "Quiet Harbor", FilePath: "/library/quiet-harbor.m4b", Format: "m4b"}
	if credit != "" {
		b.Narrator = &credit
	}
	book, err := store.CreateBook(b)
	require.NoError(t, err)
	return store, NewService(store), book
}

func applyNarrator(t *testing.T, svc *Service, book *database.Book, narrator string) {
	t.Helper()
	_, err := svc.ApplyMetadataCandidate(book.ID, MetadataCandidate{Title: book.Title, Narrator: narrator, Source: "audible"}, []string{"narrator"})
	require.NoError(t, err)
	require.Equal(t, []string{narrator}, creditedNarrators(t, svc, book.ID), "the apply must credit the reader first")
}

func creditedNarrators(t *testing.T, svc *Service, bookID string) []string {
	t.Helper()
	rows, err := svc.db.GetBookNarrators(bookID)
	require.NoError(t, err)
	var out []string
	for _, r := range rows {
		n, err := svc.db.GetNarratorByID(r.NarratorID)
		require.NoError(t, err)
		require.NotNil(t, n)
		out = append(out, n.Name)
	}
	return out
}

func setCredits(t *testing.T, store *database.PebbleStore, bookID string, names ...string) {
	t.Helper()
	var rows []database.BookNarrator
	for i, name := range names {
		n, err := store.CreateNarrator(name)
		require.NoError(t, err)
		role := "narrator"
		if i > 0 {
			role = "co-narrator"
		}
		rows = append(rows, database.BookNarrator{BookID: bookID, NarratorID: n.ID, Role: role, Position: i})
	}
	require.NoError(t, store.SetBookNarrators(bookID, rows))
}

// A book with no reader gets one from an apply. The store credits the reader
// in book_narrators, which the book page and ABS prefer over the column, but
// it ignores an emptied column. Undo must take the credit back itself, or the
// page keeps showing the undone reader.
func TestUndoLastApply_TakesBackTheNarratorCreditItAdded(t *testing.T) {
	_, svc, book := narratorUndoFixture(t, "")
	applyNarrator(t, svc, book, "John Reader")

	res, err := svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Contains(t, res.Reverted, "narrator")
	require.Empty(t, creditedNarrators(t, svc, book.ID))
	require.False(t, res.NarratorCreditsLeft)
}

func TestUndoApplyBatch_TakesBackTheNarratorCreditItAdded(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	applyNarrator(t, svc, book, "John Reader")
	history, err := store.GetBookChangeHistory(book.ID, 100)
	require.NoError(t, err)
	require.NotEmpty(t, history)

	_, err = svc.UndoApplyBatch(book.ID, history[0].BatchID)
	require.NoError(t, err)
	require.Empty(t, creditedNarrators(t, svc, book.ID))
}

func TestUndoFieldChange_TakesBackTheNarratorCreditItAdded(t *testing.T) {
	_, svc, book := narratorUndoFixture(t, "")
	applyNarrator(t, svc, book, "John Reader")

	_, err := svc.UndoFieldChange(book.ID, "narrator", nil)
	require.NoError(t, err)
	require.Empty(t, creditedNarrators(t, svc, book.ID))
}

// The credits can say more than the text did (here two readers beside a text
// that names one). Undo restores the credits that were there, not a list made
// from the text.
func TestUndoLastApply_RestoresTheExactNarratorCredits(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "Ann First")
	setCredits(t, store, book.ID, "Ann First", "Bea Second")
	applyNarrator(t, svc, book, "John Reader")

	_, err := svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Ann First", "Bea Second"}, creditedNarrators(t, svc, book.ID))
}

// Credits changed since the apply are not the apply's to take back.
func TestUndoLastApply_KeepsNarratorCreditsChangedSince(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	applyNarrator(t, svc, book, "John Reader")
	setCredits(t, store, book.ID, "John Reader", "Cal Later")

	res, err := svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"John Reader", "Cal Later"}, creditedNarrators(t, svc, book.ID))
	require.True(t, res.NarratorCreditsLeft)
}

// The reader text was changed by hand since: neither it nor its credit moves.
func TestUndoLastApply_KeepsAHandChangedNarrator(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	applyNarrator(t, svc, book, "John Reader")
	_, err := store.ModifyBook(book.ID, func(b *database.Book) error {
		hand := "Dee Hand"
		b.Narrator = &hand
		return nil
	})
	require.NoError(t, err)

	res, err := svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Contains(t, res.ChangedSince, "narrator")
	require.Equal(t, []string{"Dee Hand"}, creditedNarrators(t, svc, book.ID))
}

// Rows written before the credits were recorded do not say which credits the
// apply found, so undo leaves them and says so.
func TestUndoLastApply_UnrecordedNarratorCreditsAreReported(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	before, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	name := "John Reader"
	after, err := store.ModifyBook(book.ID, func(b *database.Book) error { b.Narrator = &name; return nil })
	require.NoError(t, err)
	_, err = svc.RecordApplyHistory(before, after, nil, "audible")
	require.NoError(t, err)

	res, err := svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Contains(t, res.Reverted, "narrator")
	require.Equal(t, []string{name}, creditedNarrators(t, svc, book.ID))
	require.True(t, res.NarratorCreditsLeft)
}

// A field that had no value goes back to no value, not to "". Some
// readers tell the two apart (GetBooksByMetadataSourceHash).
func TestUndoLastApply_RestoresNoValueAsNil(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	before, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Nil(t, before.Narrator)
	require.Nil(t, before.MetadataSource)
	require.Nil(t, before.MetadataReviewStatus)
	require.Nil(t, before.CoverURL)
	_, err = svc.ApplyMetadataCandidate(book.ID, MetadataCandidate{Title: book.Title, Narrator: "John Reader",
		Publisher: "Harbor Audio", Description: "A quiet place.", CoverURL: "https://covers.example/quiet.jpg", Source: "audible"}, nil)
	require.NoError(t, err)

	_, err = svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Nil(t, after.Narrator)
	require.Nil(t, after.Publisher)
	require.Nil(t, after.CoverURL)
	require.Nil(t, after.MetadataSource)
	require.Nil(t, after.MetadataReviewStatus)
	// The store reads a nil description as "not loaded" and would keep the
	// applied one, so this one is emptied instead.
	require.NotNil(t, after.Description)
	require.Empty(t, *after.Description)
}

// What the single-book apply's book_row_only relies on: with BookRowOnly the
// tracks keep their titles and numbers, and undo takes back the reader text,
// the credit and everything else. Without it the apply titles the tracks and
// undo leaves them titled.
func TestUndoLastApply_BookRowOnlyApplyLeavesNothingBehind(t *testing.T) {
	for _, rowOnly := range []bool{true, false} {
		store, svc, book := narratorUndoFixture(t, "")
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: book.FilePath, Format: "m4b", Title: "Side A"}))
		tracks, err := store.GetBookFiles(book.ID)
		require.NoError(t, err)

		_, err = svc.ApplyMetadataCandidateWithOptions(book.ID,
			MetadataCandidate{Title: book.Title, Narrator: "John Reader", Source: "audible"}, []string{"narrator"},
			ApplyOptions{AllowRetired: true, BookRowOnly: rowOnly, SkipHashElection: rowOnly, RequireHistory: rowOnly})
		require.NoError(t, err)
		require.Equal(t, []string{"John Reader"}, creditedNarrators(t, svc, book.ID))
		applied, err := store.GetBookFiles(book.ID)
		require.NoError(t, err)

		_, err = svc.UndoLastApply(book.ID, nil)
		require.NoError(t, err)
		after, err := store.GetBookByID(book.ID)
		require.NoError(t, err)
		require.Nil(t, after.Narrator)
		require.Empty(t, creditedNarrators(t, svc, book.ID))
		undone, err := store.GetBookFiles(book.ID)
		require.NoError(t, err)
		if rowOnly {
			require.Equal(t, tracks, applied)
			require.Equal(t, tracks, undone)
			continue
		}
		require.Equal(t, "Quiet Harbor", undone[0].Title, "control: a normal apply renames the track for good")
	}
}

// An undo that changes only the credits still marks the book: its files hold
// the undone reader.
func TestUndo_CreditsOnlyMarksTheBookForWriteBack(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "Ann First")
	setCredits(t, store, book.ID, "Ann First", "Bea Second")
	prev, err := store.GetBookNarrators(book.ID)
	require.NoError(t, err)
	ref := func(rows []database.BookNarrator) *database.MetadataChangeRef {
		return &database.MetadataChangeRef{BookNarrators: rows, BookNarratorsKnown: true}
	}
	setCredits(t, store, book.ID, "John Reader")
	next, err := store.GetBookNarrators(book.ID)
	require.NoError(t, err)
	before, err := store.GetBookByID(book.ID)
	require.NoError(t, err)

	row := &database.MetadataChangeRecord{BookID: book.ID, Field: "narrator", PreviousRef: ref(prev), NewRef: ref(next)}
	res := &UndoApplyResult{}
	svc.undoNarratorCredits(book.ID, row, next, true, res)
	require.False(t, res.NarratorCreditsLeft)
	require.Equal(t, []string{"Ann First", "Bea Second"}, creditedNarrators(t, svc, book.ID))
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, after.MetadataUpdatedAt)
	require.True(t, before.MetadataUpdatedAt == nil || after.MetadataUpdatedAt.After(*before.MetadataUpdatedAt))

	mark := *after.MetadataUpdatedAt
	svc.undoNarratorCredits(book.ID, row, prev, true, res)
	after, err = store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.True(t, after.MetadataUpdatedAt.Equal(mark), "credits already back change nothing")
}

func TestUndo_AuthorCreditsOnlyMarksTheBookForWriteBack(t *testing.T) {
	store, svc, book := narratorUndoFixture(t, "")
	first, err := store.CreateAuthor("Alfred First")
	require.NoError(t, err)
	added, err := store.CreateAuthor("Bette Added")
	require.NoError(t, err)
	prev := []database.BookAuthor{{BookID: book.ID, AuthorID: first.ID, Role: "author"}}
	next := append(prev[:1:1], database.BookAuthor{BookID: book.ID, AuthorID: added.ID, Role: "co-author", Position: 1})
	require.NoError(t, store.SetBookAuthors(book.ID, next))
	row := &database.MetadataChangeRecord{BookID: book.ID, Field: historyFieldAuthor,
		PreviousRef: &database.MetadataChangeRef{BookAuthors: prev}, NewRef: &database.MetadataChangeRef{BookAuthors: next}}
	res := &UndoApplyResult{}
	svc.undoAuthorCredits(book.ID, row, []database.MetadataChangeRecord{*row}, res)
	require.False(t, res.AuthorCreditsLeft)
	got, err := store.GetBookAuthors(book.ID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	after, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, after.MetadataUpdatedAt)
}
