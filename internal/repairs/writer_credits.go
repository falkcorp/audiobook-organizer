// file: internal/repairs/writer_credits.go
// guid: 2d552bb6-33a3-4168-9c64-c78bec530ec4

package repairs

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// A fixer that moves a book's AUTHOR CREDITS (the book_authors junction and
// the primary AuthorID) needs more than Writer.Modify: metadata history holds
// book fields, not the junction, so "undo last apply" cannot put a credit
// back. Every credit write is therefore journaled through the Writer's op
// journal (WithJournal, writer_files.go) under the apply op's id, in a change
// type the op revert (POST /operations/:id/revert) reverses. Being the same
// journal, a credit row gets its resume dedupe, and marks the book so every
// history batch the apply writes for it carries apply_op_journaled.
//
// JOURNAL FIRST, and INSIDE THE LOCK. The row is written inside the
// ModifyBookAuthors callback, from the junction that callback was handed, so
// the "previous" value it records is the one the write replaces -- not a read
// taken before the lock, which a concurrent writer could have made stale (the
// ledger-before-write bug class). A crash between the row and the write
// leaves a row whose credits the book still has; its revert is a no-op or a
// compare-and-set refusal, never an overwrite. A journal failure returns
// ErrNotJournaled and nothing is written.

// CreditStore is the book-credit write primitive.
type CreditStore interface {
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
}

// UndoEntry is one operation change row a credit write journals.
type UndoEntry struct {
	ChangeType, Field, Old, New string
}

// WithCredits wires w to write book credits through store. The rows are
// journaled through WithJournal's op journal; without it ModifyCredits and
// RecordChange fail with ErrNotJournaled.
//
// It also resolves the store's one-commit credits write (BookCreditsRowStore,
// through any opted-in decorator chain) for ModifyBookAndCredits; a store
// without it leaves that method refusing, never falling back to two writes.
func (w *Writer) WithCredits(store CreditStore) *Writer {
	w.credits = store
	w.creditsRow, _ = database.AsCapability[BookCreditsRowStore](store)
	return w
}

// BookCreditsRowStore is the store's one write of a book row together with both
// of its credit lists (database.BookCreditsModifier's ModifyBookCredits).
type BookCreditsRowStore interface {
	ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error)
}

// RecordChange journals one undo row under the apply op's id outside a
// credit write (an author row just created, a series link about to be
// written). A failure is ErrNotJournaled: do not make the write.
func (w *Writer) RecordChange(bookID string, e UndoEntry) error {
	if err := w.denyTagsOnly("RecordChange"); err != nil {
		return err
	}
	return w.Journal(bookID, e.ChangeType, e.Field, e.Old, e.New)
}

// ModifyCredits runs fn on bookID's credit junction under the book's author
// lock. fn returns the next junction and the undo row describing the change;
// the row is journaled BEFORE the junction write commits, and a journal
// failure aborts the write. fn returning database.ErrSkipBookAuthorsWrite
// journals and writes nothing; any other error from fn is returned as is
// (wrap ErrChangedSincePlan for a compare-and-set refusal).
func (w *Writer) ModifyCredits(bookID string, fn func(cur []database.BookAuthor) ([]database.BookAuthor, UndoEntry, error)) ([]database.BookAuthor, error) {
	if err := w.checkBook(bookID); err != nil {
		return nil, err
	}
	if err := w.denyTagsOnly("ModifyCredits"); err != nil {
		return nil, err
	}
	if w.credits == nil {
		return nil, errors.New("repairs: writer has no credit store")
	}
	// Beat before the author lock is taken (the journal row inside fn beats
	// again under it).
	if err := w.beat("credits of book " + bookID); err != nil {
		return nil, err
	}
	skipped := false
	next, err := w.credits.ModifyBookAuthors(bookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		out, entry, ferr := fn(cur)
		if ferr != nil {
			skipped = errors.Is(ferr, database.ErrSkipBookAuthorsWrite)
			return nil, ferr
		}
		if jerr := w.RecordChange(bookID, entry); jerr != nil {
			return nil, jerr
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	if !skipped {
		w.writes.Add(1)
	}
	return next, nil
}

// ModifyBookAndCredits changes a book's row AND its credit lists in ONE commit
// (the store's ModifyBookCredits): under the book's write stripe and both
// credit stripes it hands fn the fresh row and lists, journals the undo row fn
// returns BEFORE the commit, and commits row and lists together. There is no
// state in which the row changed and the lists did not, and no other writer of
// either can land between fn's reads and the commit; fn decides on what it is
// handed, never on a read taken earlier.
//
// It does not run the Narrator-column to junction sync, so a caller that
// changes the column leaves the junction in step itself (resolving narrator ids
// BEFORE the call: fn runs under the stripes and must do no store writes).
//
// fn returns the undo row describing the change; returning
// database.ErrSkipBookWrite writes and journals nothing, and any other error
// aborts without writing (wrap ErrChangedSincePlan for a compare-and-set
// refusal). History is recorded for the tracked fields that changed, marked
// apply_op_journaled: the lists live only in the op journal, so undo-last-apply
// must refuse the batch rather than put the row's fields back alone. The
// returned fields are the changed ones; both are nil when fn skipped. A store
// that cannot make the one commit returns an error wrapping
// database.ErrBookCreditsUnsupported.
func (w *Writer) ModifyBookAndCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) (UndoEntry, error)) ([]string, error) {
	if err := w.checkBook(bookID); err != nil {
		return nil, err
	}
	if err := w.denyTagsOnly("ModifyBookAndCredits"); err != nil {
		return nil, err
	}
	if w.creditsRow == nil {
		return nil, fmt.Errorf("repairs: book %s: %w", bookID, database.ErrBookCreditsUnsupported)
	}
	if err := w.beat("book and credits of " + bookID); err != nil {
		return nil, err
	}
	var before, after *database.Book
	skipped := false
	written, _, err := w.creditsRow.ModifyBookCredits(bookID, func(b *database.Book, c *database.BookCreditsEdit) error {
		before, after, skipped = nil, nil, false
		snap, serr := database.SnapshotBook(b)
		if serr != nil {
			return serr
		}
		entry, ferr := fn(b, c)
		if ferr != nil {
			skipped = errors.Is(ferr, database.ErrSkipBookWrite)
			return ferr
		}
		if jerr := w.RecordChange(bookID, entry); jerr != nil {
			return jerr
		}
		post, perr := database.SnapshotBook(b)
		if perr != nil {
			return perr
		}
		before, after = snap, post
		return nil
	})
	if err != nil {
		return nil, err
	}
	if skipped {
		return nil, nil
	}
	if written == nil {
		return nil, fmt.Errorf("%w: book %s vanished", ErrChangedSincePlan, bookID)
	}
	w.writes.Add(1)
	hist := w.core.History()
	fields, _ := hist.RecordDiff(bookID, hist.NewBatchID(), before, after, w.journaledBook(bookID))
	return fields, nil
}

// SetPrimaryAuthor rewrites bookID's primary AuthorID from `from` to `to`
// (nil clears it), only while it still names from. It records the
// author_id change in metadata history for the book's history view, marked
// apply_op_journaled: the credit junction moved with it lives only in the op
// journal, so "undo last apply" must refuse this batch rather than put the
// primary back alone. A book this writer journaled nothing for (a caller
// without the credit move, or no journal wired) is marked apply_incomplete,
// which undo-last-apply refuses too. Returns ErrChangedSincePlan when the
// primary no longer names from.
func (w *Writer) SetPrimaryAuthor(bookID string, from int, to *database.Author) error {
	return w.SetPrimaryAuthorFrom(bookID, &from, to)
}

// SetPrimaryAuthorFrom is SetPrimaryAuthor for a primary that may be unset:
// from nil means the book has no primary author now (a survivor given an
// author it lacked), and the write lands only while that is still true.
func (w *Writer) SetPrimaryAuthorFrom(bookID string, from *int, to *database.Author) error {
	if err := w.checkBook(bookID); err != nil {
		return err
	}
	if err := w.denyTagsOnly("SetPrimaryAuthor"); err != nil {
		return err
	}
	if err := w.beat("primary author of book " + bookID); err != nil {
		return err
	}
	var before, after *int
	written, err := w.store.ModifyBook(bookID, func(b *database.Book) error {
		if (b.AuthorID == nil) != (from == nil) || (from != nil && *b.AuthorID != *from) {
			return fmt.Errorf("%w: book %s primary author is no longer %s", ErrChangedSincePlan, bookID, intStringOrNone(from))
		}
		if from != nil {
			was := *from
			before = &was
		}
		b.AuthorID, b.Author = nil, nil
		after = nil
		if to != nil {
			id := to.ID
			a := *to
			b.AuthorID, b.Author = &id, &a
			after = &id
		}
		return nil
	})
	if err != nil {
		return err
	}
	if written == nil {
		return fmt.Errorf("%w: book %s vanished", ErrChangedSincePlan, bookID)
	}
	w.writes.Add(1)
	hist := w.core.History()
	batchID := hist.NewBatchID()
	now := time.Now()
	hist.RecordField(bookID, "author_id", jsonString(intString(before)), jsonString(intString(after)), batchID, now)
	marker := ChangeTypeApplyIncomplete
	if w.journaledBook(bookID) {
		marker = ChangeTypeApplyOpJournaled
	}
	if merr := hist.RecordMarker(bookID, marker, batchID, now); merr != nil {
		w.log.Error("%s: undo-last-apply marker not recorded: book_id=%s batch_id=%s err=%s",
			w.source, logger.SanitizeLogValue(bookID), batchID, logger.SanitizeLogValue(merr.Error()))
	}
	return nil
}

func intStringOrNone(p *int) string {
	if p == nil {
		return "unset"
	}
	return strconv.Itoa(*p)
}

func intString(p *int) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(*p)
}
