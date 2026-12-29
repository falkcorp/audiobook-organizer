// file: internal/books/store/modify_live_book.go
// guid: e51a5dfa-d294-4ff7-a991-b596b5ab07a6

package store

// ModifyLiveBook is ModifyBook for a writer nobody asked for this one book: a
// scheduled job, a backfill, a whole-library fixer. When the row read under the
// book's write lock is retired (Book.IsRetired: in the trash, or merged into
// another book) fn does not run and nothing is written.
//
// retired reports that. It is a result rather than an error or a silent skip
// because ErrSkipBookWrite comes back as (row, nil), which most callers count
// as a book they changed: a caller has to say what a retired book means for its
// own counters. The returned row is then the row as read.
//
// The check has to be here, on the row under the lock. A list read earlier in
// the run can predate the trash or the merge by hours.
//
// A writer that must reach retired rows calls ModifyBook itself: one that moves
// a reference (an author, series or publisher merged away, a file that moved),
// one that changes the book's lifecycle (trash, merge, restore, undo), or a
// person's own edit. internal/arch's TestRawBookWrites_AreAllReviewed lists
// every such call with its reason.
func ModifyLiveBook(m BookModifier, id string, fn func(*Book) error) (written *Book, retired bool, err error) {
	live := LiveBooks{BookModifier: m}
	written, err = live.ModifyBook(id, fn)
	return written, live.Retired, err
}

// LiveBooks is a BookModifier whose ModifyBook leaves a retired row as it is and
// records that in Retired. It lets a helper that takes a BookModifier
// (ModifyBookRespectingLocks) write live books only. Use one per book.
type LiveBooks struct {
	BookModifier
	// Retired is whether the last ModifyBook found the book retired.
	Retired bool
}

// ModifyBook implements BookModifier.
func (l *LiveBooks) ModifyBook(id string, fn func(*Book) error) (*Book, error) {
	l.Retired = false
	return l.BookModifier.ModifyBook(id, func(cur *Book) error {
		if l.Retired = cur.IsRetired(); l.Retired {
			return ErrSkipBookWrite
		}
		return fn(cur)
	})
}

// BookAuthorsModifier is the write ModifyLiveBookAuthors makes.
type BookAuthorsModifier interface {
	ModifyBookAuthors(bookID string, fn func([]BookAuthor) ([]BookAuthor, error)) ([]BookAuthor, error)
}

// ModifyLiveBookAuthors is ModifyLiveBook for a book's author credits: a retired
// book's list is left as it is and fn does not run.
//
// The credits have their own lock, so the check and the write are made inside
// the book's: a ModifyBook that never rewrites the row (book, then
// book_authors, the store's lock order). A trash or merge therefore cannot land
// between them. A book with no row is not written: missing is true.
func ModifyLiveBookAuthors(books BookModifier, authors BookAuthorsModifier, bookID string, fn func([]BookAuthor) ([]BookAuthor, error)) (retired, missing bool, err error) {
	var writeErr error
	row, retired, err := ModifyLiveBook(books, bookID, func(*Book) error {
		_, writeErr = authors.ModifyBookAuthors(bookID, fn)
		return ErrSkipBookWrite
	})
	if err == nil {
		err = writeErr
	}
	return retired, err == nil && row == nil, err
}
