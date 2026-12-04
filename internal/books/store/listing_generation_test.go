// file: internal/books/store/listing_generation_test.go
// version: 1.0.0
// guid: 8d41c6a7-52fb-4e0a-a3d9-7b6e1f90c284
// last-edited: 2026-12-04

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// listingWatch asserts, in both directions, that ListingGeneration (the counter a
// cache of the chapter review queue is compared with besides ChapterGeneration)
// moved for a write and did not for a read.
type listingWatch struct {
	t    *testing.T
	s    *PebbleStore
	last uint64
}

func watchListing(t *testing.T, s *PebbleStore) *listingWatch {
	return &listingWatch{t: t, s: s, last: s.ListingGeneration()}
}

func (w *listingWatch) moved(what string) {
	w.t.Helper()
	now := w.s.ListingGeneration()
	require.Greater(w.t, now, w.last, "%s did not move the listing generation", what)
	w.last = now
}

func (w *listingWatch) unmoved(what string) {
	w.t.Helper()
	require.Equal(w.t, w.last, w.s.ListingGeneration(), "%s moved the listing generation", what)
}

// Every writer of a row the queue lists from moves the listing generation, and a
// reader that sees the new generation reads the new row: the bump follows the
// write-through into the memdb the readers use.
func TestListingGeneration_MovesForEveryBookAndFileWriter(t *testing.T) {
	fx := newRetiredFixture(t) // a live memdb, a holder, a shell and a retired version
	s := fx.ps
	w := watchListing(t, s)

	book, err := s.CreateBook(&Book{Title: "Year One", FilePath: "/lib/Gotham/year-one"})
	require.NoError(t, err)
	w.moved("CreateBook")

	seven := 600
	row := fx.create(t, book.ID, BookFile{FilePath: "/lib/Gotham/year-one/01.mp3", FileHash: "lg-hash-1", Duration: &seven})
	w.moved("CreateBookFile")

	core := func() BookFileCore {
		t.Helper()
		all, err := s.GetAllBookFilesCore()
		require.NoError(t, err)
		for _, f := range all {
			if f.ID == row.ID {
				return f
			}
		}
		t.Fatalf("file %s not in GetAllBookFilesCore", row.ID)
		return BookFileCore{}
	}
	_ = core()
	w.unmoved("reading the book files")

	reprobed := 1200
	updated := *row
	updated.Duration = &reprobed
	require.NoError(t, s.UpdateBookFile(row.ID, &updated))
	w.moved("UpdateBookFile (a duration re-probe)")
	require.Equal(t, reprobed, *core().Duration, "a reader that sees the new generation must see the new duration")

	title := "Disc 1"
	_, _, err = s.PatchBookFileFields(book.ID, row.ID, BookFileFieldPatch{Title: &title})
	require.NoError(t, err)
	w.moved("PatchBookFileFields")

	flag := true
	soft := *book
	soft.MarkedForDeletion = &flag
	_, err = s.UpdateBook(book.ID, &soft)
	require.NoError(t, err)
	w.moved("UpdateBook (a soft-delete)")
	rows, err := s.ListBookSearchRows()
	require.NoError(t, err)
	for _, r := range rows {
		require.NotEqual(t, book.ID, r.ID, "a soft-deleted book must be gone by the time the generation moved")
	}

	require.NoError(t, s.DeleteBookFile(row.ID))
	w.moved("DeleteBookFile")

	retired := fx.create(t, fx.shell.ID, BookFile{FilePath: "/lib/Gotham/ret/lg/01.mp3", FileHash: "lg-hash-2"})
	w.moved("CreateBookFile on another book")
	require.NoError(t, fx.retire(t, retired))
	w.moved("RetireBookFiles")

	moveSrc := fx.create(t, fx.holder.ID, BookFile{FilePath: "/lib/Gotham/mv/01.mp3", FileHash: "lg-hash-3"})
	w.moved("CreateBookFile for a move")
	require.NoError(t, s.MoveBookFilesToBook([]string{moveSrc.ID}, fx.holder.ID, fx.shell.ID))
	w.moved("MoveBookFilesToBook (a merge repoints files)")

	_, err = s.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	w.moved("CreateAuthor (the author name a listing shows)")

	require.NoError(t, s.DeleteBook(book.ID))
	w.moved("DeleteBook")
}

// The active version decides which of a book's files the queue counts, and the
// version rows are not mirrored in the memdb, so their writers bump it themselves.
func TestListingGeneration_MovesForTheVersionWriters(t *testing.T) {
	fx := newRetiredFixture(t)
	s := fx.ps
	w := watchListing(t, s)

	active, err := s.CreateBookVersion(&BookVersion{BookID: fx.holder.ID, Status: BookVersionStatusActive, Format: "m4b", Source: "manual"})
	require.NoError(t, err)
	w.moved("CreateBookVersion")
	ids, err := s.ActiveVersionIDs()
	require.NoError(t, err)
	require.Equal(t, map[string]string{fx.holder.ID: active.ID}, ids, "the shell has no active version and the retired one is not active")
	w.unmoved("ActiveVersionIDs")

	alt := *active
	alt.Status = BookVersionStatusAlt
	require.NoError(t, s.UpdateBookVersion(&alt))
	w.moved("UpdateBookVersion (the active version swapped out)")
	ids, err = s.ActiveVersionIDs()
	require.NoError(t, err)
	require.Empty(t, ids)

	require.NoError(t, s.DeleteBookVersion(active.ID))
	w.moved("DeleteBookVersion")
	require.NoError(t, s.DeleteBookVersion(active.ID))
	w.unmoved("a delete of a version that is already gone")
}
